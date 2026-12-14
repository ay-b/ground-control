package main

import (
	"context"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/haul"
)

// dataHost finds the host folder that is this hub's /data, by asking the engine about the hub's own container.
func dataHost(d *docker.Client, self string) func() string {
	return func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		info, err := d.Inspect(ctx, self)
		if err != nil {
			return ""
		}
		for _, m := range info.Mounts {
			if m.Destination == "/data" {
				return m.Source
			}
		}
		return ""
	}
}

// haulHelper is the helper of a haul-out: the Docker socket, the old data and the agent volumes read only.
func haulHelper(d *docker.Client, main, image, prefix string, slugs func() []string) *haul.ContainerHelper {
	return &haul.ContainerHelper{Docker: d, Image: image, DataHost: dataHost(d, main), Slugs: slugs, Prefix: prefix}
}
