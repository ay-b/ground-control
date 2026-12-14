package orch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// The deployer image is built by `docker compose --profile build build deployer-image` and by every deploy's build phase, and a
// `docker image prune` or a clean by hand can remove it. A deploy cannot start its first phase without it.

const defaultCLIImage = "docker:27-cli"

// missingImage is the plain failure: the image, why it could not be had, and the one command that makes it.
func missingImage(image string, why error) error {
	return fmt.Errorf("the deployer image %s is missing and could not be rebuilt (%v). On the host run: docker compose --profile build build deployer-image", image, why)
}

// EnsureImage checks that the deployer image of the :latest tag exists, and when it does not, builds it through the Docker API from the
// source of commit sha: the archive of repoURL at that commit, built with Dockerfile.deploy and the build argument DOCKER_CLI_IMAGE, as
// compose.yml's deployer-image does. rebuilt says it was built; log is what the build said. token may be "".
func (d *Deployer) EnsureImage(ctx context.Context, repoURL, sha, token string) (rebuilt bool, log string, err error) {
	image := d.Main + "-deployer:latest"
	_, err = d.Docker.ImageID(ctx, image)
	if err == nil {
		return false, "", nil
	}
	var de *docker.Error
	if !errors.As(err, &de) || de.Status != http.StatusNotFound {
		return false, "", fmt.Errorf("the deployer image %s could not be looked up: %w", image, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	src, err := d.fetchSource(ctx, repoURL, sha, token)
	if err != nil {
		return false, "", missingImage(image, err)
	}
	cli := os.Getenv("DOCKER_CLI_IMAGE")
	if cli == "" {
		cli = defaultCLIImage
	}
	tail, err := d.Docker.BuildFile(ctx, image, "Dockerfile.deploy", map[string]string{"DOCKER_CLI_IMAGE": cli}, nil, src)
	log = fmt.Sprintf("deployer image %s was missing; built from commit %.7s with Dockerfile.deploy, DOCKER_CLI_IMAGE=%s\n%s", image, sha, cli, tail)
	if err != nil {
		return false, log, missingImage(image, err)
	}
	if _, err := d.Docker.ImageID(ctx, image); err != nil {
		return false, log, missingImage(image, fmt.Errorf("the build ended but the image is not there: %w", err))
	}
	return true, log, nil
}

// fetchSource downloads the archive of a commit from the forge and returns it as a build context: a plain tar with the repository's
// files at its top, which is how the archive's single top folder is dropped.
func (d *Deployer) fetchSource(ctx context.Context, repoURL, sha, token string) ([]byte, error) {
	if !strings.HasPrefix(repoURL, "http") {
		return nil, errors.New("the repository has no HTTP address to fetch the source from")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(repoURL, ".git")+"/archive/"+sha+".tar.gz", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.SetBasicAuth("deploy-token", token)
	}
	client := d.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("the source could not be downloaded")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the git host answered %s for the source archive", res.Status)
	}
	return repack(io.LimitReader(res.Body, 512<<20))
}

func repack(in io.Reader) ([]byte, error) {
	gz, err := gzip.NewReader(in)
	if err != nil {
		return nil, fmt.Errorf("the source archive is not readable: %w", err)
	}
	tr := tar.NewReader(gz)
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	hasFile := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the source archive is not readable: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		_, name, _ := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "" || strings.Contains(name, "..") {
			continue
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return nil, err
			}
			if name == "Dockerfile.deploy" {
				hasFile = true
			}
		}
	}
	if !hasFile {
		return nil, errors.New("the source archive has no Dockerfile.deploy")
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
