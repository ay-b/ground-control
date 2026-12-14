package orch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	"ground-control/internal/docker"
)

// The images of this repository that `bridge docker build NAME` may build: the name, the suffix of the image's repository after the
// main service's name, and the Dockerfile of the repository that makes it. Nothing else is ever built from a request.
type imageDef struct{ suffix, dockerfile string }

var imageDefs = map[string]imageDef{
	"main":     {"", "Dockerfile"},
	"agent":    {"-agent", "Dockerfile.agent"},
	"deployer": {"-deployer", "Dockerfile.deploy"},
	"haul":     {"-haul", "Dockerfile.haul"},
	"docs":     {"-docs", "Dockerfile.docs"},
}

// BuildableImages are the names of the allow-list, sorted.
func BuildableImages() []string {
	names := make([]string, 0, len(imageDefs))
	for n := range imageDefs {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// HasDeployerImage says whether the deployer image of the :latest tag is there; a daemon that cannot be asked is an error.
func (d *Deployer) HasDeployerImage(ctx context.Context) (bool, error) {
	_, err := d.Docker.ImageID(ctx, d.Main+"-deployer:latest")
	if err == nil {
		return true, nil
	}
	var de *docker.Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound {
		return false, nil
	}
	return false, fmt.Errorf("the deployer image could not be looked up: %w", err)
}

// BuildNamed builds one image of the allow-list, tagged :latest, from the archive of commit sha of repoURL, with the Dockerfile and the
// build arguments that compose.yml gives it. tail is the end of the build's output. It builds whether or not the image is there.
func (d *Deployer) BuildNamed(ctx context.Context, repoURL, sha, token, name string) (tail string, err error) {
	def, ok := imageDefs[name]
	if !ok {
		return "", fmt.Errorf("%q is not an image this repository builds; the choices are %v", name, BuildableImages())
	}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Minute)
	defer cancel()
	src, err := d.fetchSource(ctx, repoURL, sha, token)
	if err != nil {
		return "", fmt.Errorf("the source of main could not be had: %w", err)
	}
	var args map[string]string
	if name == "deployer" {
		cli := os.Getenv("DOCKER_CLI_IMAGE")
		if cli == "" {
			cli = defaultCLIImage
		}
		args = map[string]string{"DOCKER_CLI_IMAGE": cli}
	}
	image := d.Main + def.suffix + ":latest"
	tail, err = d.Docker.BuildFile(ctx, image, def.dockerfile, args, nil, src)
	if err != nil {
		return tail, fmt.Errorf("the build of %s failed: %w", image, err)
	}
	if _, err := d.Docker.ImageID(ctx, image); err != nil {
		return tail, fmt.Errorf("the build of %s ended but the image is not there: %w", image, err)
	}
	return tail, nil
}
