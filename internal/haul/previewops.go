package haul

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// PreviewName is the marker file in the preview folder of the new host (<dir>/preview-data, never the real data folder): while it is there the hub starts read-only, in preview mode.
// Its content is the nonce of the run, which the preview serves at /preview-nonce. The preview folder is deleted before the final pass.
const PreviewName = "PREVIEW"

// SnapshotName is the file in the haul folder of the old hub the snapshot is written to. The haul folder is never rsynced as a
// folder; the snapshot goes by its own rsync, and the old hub deletes it at once.
const SnapshotName = "preview.db"

var nonceRe = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// previewShipScript runs in the helper: the snapshot goes to the new host under the name of the database, the owners are set, and the
// marker is written last. A hub that finds the marker must find the whole database.
func (o *RealOps) previewShipScript(nonce string) string {
	d := o.previewDir()
	return fmt.Sprintf("set -e\n$GC_SSH %s\n$GC_SSH %s\n$GC_SSH %s\nrsync "+rsyncCore+` --rsh="$GC_RSYNC_E" --rsync-path="sudo rsync" "$GC_SRC"/haul/%s "$GC_DEST":%s`+"\n%s\nprintf %%s %s | $GC_SSH %s\n",
		remoteSh(dockerFn+"docker rm -f "+q(o.Hub)+" >/dev/null 2>&1"), o.removePreviewScript(), "sudo mkdir -p "+q(d), SnapshotName, q(d+"/"+CheckedFiles[0]), o.chownIn(d), q(nonce), dq("sudo tee "+q(d+"/"+PreviewName)+" >/dev/null"))
}

// previewStartScript starts the preview on the new host: the hub with no Docker socket (a container of its own, on the compose network),
// and Traefik for the dashboard route only, after the hub has written the files Traefik reads (it cannot restart Traefik without the socket).
func (o *RealOps) previewStartScript(p Params) string {
	d := o.dir()
	hosts := hubHosts(p.NewAddr)
	env := fmt.Sprintf("GC_DATA_DIR=%s\nGC_HOSTS=%s\nGC_REACH=%s\nGC_WEB=%s\n", o.previewDir(), hosts, p.Reach, p.WebAccess)
	if p.WebAccess == "public" { // compose binds 443 to 127.0.0.1 by default; deploy.sh does the same switch
		env += "GC_TRAEFIK_TLS=0.0.0.0\n"
	}
	s := dockerFn + fmt.Sprintf(`cd %[1]s/unpack/src && printf %%s %[2]s > .env && `, q(d), q(env)) + tagImages() +
		fmt.Sprintf(`docker rm -f %[1]s >/dev/null 2>&1; docker compose run -T --rm --no-deps rustfs-init </dev/null && `+
			`docker run -d --name %[1]s --user `+hubOwner+`  --network ground-control_default -e GC_MAIN=%[1]s -e GC_HOSTS=%[2]s -e GC_WEB=%[3]s -e GC_REACH=%[4]s `+
			`-e GC_RUSTFS_ENDPOINT=rustfs:9000 -e GC_SOURCE= -e GC_BOILERPLATE= -v %[5]s:/data -p 127.0.0.1:8765:8765 ground-control:latest >/dev/null`,
			q(o.Hub), q(hosts), q(p.WebAccess), q(p.Reach), q(o.previewDir()))
	s += `; n=0; until curl -fsS -m 5 -o /dev/null ` + HubURL + `; do n=$((n+1)); [ $n -lt 24 ] || { echo "the preview hub does not answer" >&2; exit 1; }; sleep 5; done`
	if p.WebAccess != "tunnel" {
		s += fmt.Sprintf(`; n=0; until grep -q certificatesResolvers %s; do n=$((n+1)); [ $n -lt 12 ] || { echo "the preview hub wrote no Traefik file" >&2; exit 1; }; sleep 5; done; `, q(o.previewDir()+"/traefik/static.yml")) +
			`docker compose --profile artifacts up -d --no-build traefik`
	}
	return s
}

// Preview is the step of the preview on the new host.
func (o *RealOps) Preview(ctx context.Context, in Input) error {
	if o.Snapshot == nil || o.DataDir == "" {
		return ErrNotImplemented
	}
	if !nonceRe.MatchString(in.Nonce) {
		return errors.New("the run has no usable nonce")
	}
	snap := filepath.Join(o.DataDir, "haul", SnapshotName)
	if err := os.MkdirAll(filepath.Dir(snap), 0o700); err != nil {
		return err
	}
	_ = os.Remove(snap) // VACUUM INTO refuses a file that exists
	defer os.Remove(snap)
	if err := o.Snapshot(snap); err != nil {
		return fmt.Errorf("the snapshot of the database failed: %w", err)
	}
	if _, err := o.local(ctx, in, o.previewShipScript(in.Nonce)); err != nil {
		return err
	}
	_, err := o.remote(ctx, in, o.previewStartScript(in.Params))
	return err
}

// removeDataScript removes the data folder and the volumes of the run on the new host.
func (o *RealOps) removeDataScript() string {
	d := o.dir() + "/data"
	if !path.IsAbs(d) || path.Clean(d) != d || d == "/data" || strings.ContainsAny(d, "\n\r\x00*?[") {
		return `echo "the data folder of the new host is not a safe path to remove" >&2; exit 1`
	}
	s := dockerFn + `sudo rm -rf ` + q(d)
	for _, slug := range o.allSlugs() {
		s += ` && docker volume rm -f ` + q(VolumeName(o.Prefix, slug))
	}
	return s
}

// RemoveData is the revert: nothing of the copy stays on the new host.
func (o *RealOps) RemoveData(ctx context.Context, in Input) error {
	_, err := o.remote(ctx, in, o.removeDataScript())
	return errors.Join(err, o.sudoCleanup(ctx, in)) // RemoveTarget left the password files for this script
}

var _ Previewer = (*RealOps)(nil)

// ImageCount is how many of the images of the system the new host has.
func (o *RealOps) ImageCount(ctx context.Context, in Input) (int, error) {
	out, err := o.remote(ctx, in, dockerFn+`n=0; for i in `+strings.Join(shipped, " ")+`; do docker image inspect "$i:latest" >/dev/null 2>&1 && n=$((n+1)); done; echo $n`)
	if err != nil {
		return 0, err
	}
	n, err := num(out)
	return int(n), err
}
