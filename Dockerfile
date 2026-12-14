# The main service. It holds /var/run/docker.sock, which is root on the host.
# The deploy build passes the exact golang image it pulled (GO_IMAGE); the default is what a plain build uses.
ARG GO_IMAGE=golang:1.27
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /gc ./cmd/gc && mkdir -p /empty

FROM scratch
COPY --from=build /gc /gc
# For the forge: scratch trusts no certificate by itself.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /empty /tmp
# The image starts in canary mode when asked (GC_CANARY=1); a deploy only runs an old image that says so.
LABEL gc.canary="1"
ENTRYPOINT ["/gc", "serve"]
