# dhcplb — DHCPv4/v6 relay load balancer
#
# Build:
#   docker build -t dhcplb .

# ── Stage 1: build ──────────────────────────────────────────────────────────
FROM golang:1.25-alpine AS builder

WORKDIR /src

# Cache module downloads separately from source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/dhcplb .

# ── Stage 1b: unit-test gate ────────────────────────────────────────────────
# The runtime stage copies the binary from THIS stage, so a failing test
# fails the whole image build (and therefore any push).
FROM builder AS test
RUN go test ./...

# ── Stage 2: runtime ─────────────────────────────────────────────────────────
FROM alpine:3.20

ARG BUILD_DATE
ARG VCS_REF=unknown
ARG VERSION=dev

LABEL org.opencontainers.image.title="dhcplb" \
      org.opencontainers.image.description="DHCPv4/v6 relay load balancer" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.revision="${VCS_REF}" \
      org.opencontainers.image.version="${VERSION}"

# tini gives the server correct PID-1 / signal handling. libcap provides
# setcap (below) and getcap (to check it).
RUN apk add --no-cache tini libcap && \
    addgroup -S dhcplb && adduser -S -G dhcplb -H dhcplb

COPY --from=test /out/dhcplb /usr/local/bin/dhcplb

# Bind 67/547 as the non-root user in the HOST network namespace. A container
# with its own netns gets Docker's per-namespace ip_unprivileged_port_start=0,
# which is the only reason the non-root user could bind them so far; under
# network_mode: host the host's own value (1024 on the fleet) applies and the
# bind fails with EACCES. cap_add would not help -- Docker sets no ambient
# set, so a non-root USER loses it -- but a FILE capability is applied on exec.
RUN setcap cap_net_bind_service=+ep /usr/local/bin/dhcplb

# Default runtime config — override by mounting your own files over
# /etc/dhcplb/, or by pointing -config/-overrides elsewhere via CMD.
# NOTE: the bundled hosts-v4.txt / hosts-v6.txt are empty placeholders, so the
# default CMD starts with no load-balancing backends. Mount real host lists
# before expecting non-override traffic to be served.
COPY config.json overrides.json hosts-v4.txt hosts-v6.txt /etc/dhcplb/

RUN chown -R dhcplb:dhcplb /etc/dhcplb
USER dhcplb
WORKDIR /etc/dhcplb

# DHCPv4
EXPOSE 67/udp
# DHCPv6
EXPOSE 547/udp

ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/dhcplb"]
CMD ["-config=/etc/dhcplb/config.json", "-overrides=/etc/dhcplb/overrides.json"]
