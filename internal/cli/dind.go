package cli

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"ground-control/internal/proto"
)

const dindUsage = "bridge dind up [--hours N] [--storage-driver vfs|overlay2|fuse-overlayfs] | exec [--timeout N] -- COMMAND... | put LOCALPATH DEST | status | down"

// dindPutMax is the biggest tar `bridge dind put` sends; the hub refuses more.
const dindPutMax = 500 << 20

// parseDind reads `bridge dind ...`. For exec, everything after "--" is the command, as it is, one word each.
func parseDind(r *proto.CLIRequest, args []string) error {
	usage := errors.New(dindUsage)
	if len(args) == 0 {
		return usage
	}
	r.Kind, args = args[0], args[1:]
	switch r.Kind {
	case "status", "down":
		if len(args) != 0 {
			return usage
		}
	case "up":
		for i := 0; i < len(args); i += 2 {
			if i+1 >= len(args) {
				return usage
			}
			switch args[i] {
			case "--hours":
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					return usage
				}
				r.Hours = n
			case "--storage-driver":
				r.Text = args[i+1]
			default:
				return usage
			}
		}
	case "exec":
		for len(args) > 0 && args[0] != "--" {
			if args[0] != "--timeout" || len(args) < 2 {
				return usage
			}
			n, err := strconv.Atoi(args[1])
			if err != nil || n <= 0 {
				return usage
			}
			r.Timeout, args = n, args[2:]
		}
		if len(args) < 2 {
			return errors.New("bridge dind exec [--timeout N] -- COMMAND...: put -- before the command")
		}
		r.Names = args[1:]
	case "put":
		if len(args) != 2 {
			return usage
		}
		if _, err := os.Stat(args[0]); err != nil {
			return fmt.Errorf("%s: %v", args[0], err)
		}
		r.File, r.Text = args[0], args[1]
	default:
		return usage
	}
	return nil
}

// tarPath writes a tar of a file (named by its base name) or of a folder (its contents, relative) to a temp file that is already
// unlinked, and returns it open at the start with its size. Links and special files are skipped: only files and folders go.
func tarPath(p string) (*os.File, int64, error) {
	p = filepath.Clean(p)
	info, err := os.Stat(p)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.CreateTemp("", "bridge-dind-*.tar")
	if err != nil {
		return nil, 0, err
	}
	os.Remove(f.Name())
	fail := func(err error) (*os.File, int64, error) { f.Close(); return nil, 0, err }
	tw := tar.NewWriter(f)
	add := func(file, name string, fi fs.FileInfo) error {
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name, hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = filepath.ToSlash(name), 0, 0, "", ""
		if fi.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			src, err := os.Open(file)
			if err != nil {
				return err
			}
			defer src.Close()
			if _, err := io.Copy(tw, io.LimitReader(src, hdr.Size)); err != nil {
				return err
			}
		}
		return nil
	}
	if info.IsDir() {
		err = filepath.WalkDir(p, func(file string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if file == p {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(p, file)
			if err != nil {
				return err
			}
			return add(file, rel, fi)
		})
	} else {
		err = add(p, filepath.Base(p), info)
	}
	if err == nil {
		err = tw.Close()
	}
	if err != nil {
		return fail(err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err == nil && size > dindPutMax {
		err = fmt.Errorf("%s is %d MB as a tar: the limit is %d MB", p, size>>20, dindPutMax>>20)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		return fail(err)
	}
	return f, size, nil
}

// putDind sends the tar of r.File, streamed from a temp file, to the hub.
func putDind(url, slug, token string, r proto.CLIRequest) (*http.Response, error) {
	f, size, err := tarPath(r.File)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, url+"/agent/dind-put?"+neturl.Values{"dest": {r.Text}}.Encode(), f)
	if err != nil {
		f.Close()
		return nil, err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/x-tar")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GC-Agent", slug)
	return (&http.Client{Timeout: 40 * time.Minute}).Do(req)
}
