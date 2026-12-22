# qits-system-runner-godaemon: the target runner, in Go (qits-4294).
#
# THE ARTIFACT IS AN IMAGE, as the Java runner's was: a target runner is the static
# `qits-system-runner` binary inside a container on its node, under docker's restart policy, with
# the host's docker socket bind-mounted. The install script qits-system renders `docker run`s it,
# and a runner rolls itself over by starting a successor from the next tag of the same image, so the
# image name (qits/qits-system-runner), the binary's path, the entrypoint and the state directory are
# the Java image's, unchanged.
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --build-arg QITS_VERSION=<version> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .

ARG QITS_DOMAIN=wohlben.eu

# --- build: one static Go binary (CGO_ENABLED=0) ----------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ARG QITS_VERSION=dev
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    exit "$status"
COPY . .
RUN GOPROXY=off go build -trimpath \
    -ldflags "-s -w -X qits.wohlben.eu/qits-system-runner-godaemon/internal/buildinfo.Version=${QITS_VERSION}" \
    -o /out/qits-system-runner ./cmd/qits-system-runner

# --- the binary's smoke (the Java Dockerfile's, qits-3756) --------------------------------------
# THE VERSION PROBE: QITS_SYSTEM_RUNNER_PRINT_VERSION=1 prints exactly the version the release
# stamped, under `env -i` so nothing of this RUN's environment can stand in for it.
# THE NO-ENVIRONMENT PROBE: the line an operator who ran the image bare gets, exit 2.
RUN binary=/out/qits-system-runner; \
    printed=$(env -i QITS_SYSTEM_RUNNER_PRINT_VERSION=1 "$binary"); \
    [ "$printed" = "$QITS_VERSION" ] || { \
      echo "the binary printed version '$printed', the build stamped '$QITS_VERSION'" >&2; exit 1; }; \
    code=0; \
    env -i "$binary" >/dev/null 2>&1 || code=$?; \
    [ "$code" = 2 ] || { echo "the runner binary started with no environment exited $code, expected 2" >&2; exit 1; }; \
    echo "qits-system-runner built: version $printed, $(sha256sum "$binary" | cut -d' ' -f1)"

# --- image: THE ARTIFACT, AND THE DEFAULT (LAST) STAGE ------------------------------------------
# The official docker CLI image, pinned to the Java image's full version, through the platform's
# Docker Hub mirror: the runner shells `docker` for every container it starts, removes and
# inspects, against the host's daemon through the bind-mounted socket. The static binary needs no
# libc from the base.
#
# conntrack-tools (qits-3554): the base is Alpine, and the edge area's UdpConntrackSweep runs
# `conntrack -D` from this image.
#
# ENTRYPOINT replaces the base's docker-entrypoint.sh, and the empty CMD drops its `sh`, which would
# otherwise arrive as the runner's first argument. It runs as root: the socket it is handed is
# root-equivalent whoever holds it, and a user inside the image would need the socket's group id,
# which differs per host. The state directory is where the install script mounts the state volume.
#
# HEALTHCHECK: new against the Java image, which had none (qits-4294 asks for it). `health` reads
# one file's mtime (<state dir>/heartbeat, touched on every Heartbeat sent while connected), so it
# is cheap enough for docker to run every 30 s. Nothing in the rollover or the install script
# gates on it; it only makes `docker ps` say whether the runner is talking to qits-system.
FROM registry.qits.${QITS_DOMAIN}/hub/library/docker:29.8.1-cli AS image
RUN apk add --no-cache conntrack-tools
COPY --from=build /out/qits-system-runner /usr/local/bin/qits-system-runner
RUN mkdir -p /var/lib/qits-system-runner && chmod 700 /var/lib/qits-system-runner
HEALTHCHECK --interval=30s --timeout=5s --start-period=120s --retries=3 \
  CMD ["/usr/local/bin/qits-system-runner", "health"]
ENTRYPOINT ["/usr/local/bin/qits-system-runner"]
CMD []
