package main

import (
	"context"
	"flag"

	"ground-control/internal/haul"
	"ground-control/internal/web"
)

// haulStatus serves the status page of a move: the final script of the helper starts it, in a container, while the old hub is stopped.
func haulStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("haul-status", flag.ContinueOnError)
	file := fs.String("file", "/haul/"+haul.StatusFile, "the status file")
	addr := fs.String("addr", ":"+haul.StatusPort, "the address to listen on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return web.NewHaulStatus(*file).Serve(ctx, *addr)
}
