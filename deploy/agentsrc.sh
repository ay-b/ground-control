#!/bin/sh
# Prints a hash of everything the agent image is made of: the programs an agent runs (gc agent and the bridge command, so
# internal/agent, internal/cli, internal/proto and internal/repo, and the entry point in cmd), its Dockerfile and the
# dependencies. The main service's code, the web pages and the tests are not in it. When the hash of a new commit is the
# running agent image's, the agents keep that image: they are not recreated, and Claude is not restarted.
# usage: agentsrc.sh DIR
set -eu
cd "$1"
for p in cmd internal/agent internal/cli internal/proto internal/repo Dockerfile.agent go.mod go.sum; do
	[ -e "$p" ] && find "$p" -type f ! -name '*_test.go'
done | LC_ALL=C sort | xargs sha256sum | sha256sum | cut -d' ' -f1
