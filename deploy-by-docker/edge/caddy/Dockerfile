FROM docker.io/library/caddy:2.11.9-builder-alpine AS builder
RUN xcaddy build v2.11.9 \
    --with github.com/hslatman/caddy-crowdsec-bouncer/http@v0.15.0

FROM docker.io/library/caddy:2.11.9-alpine
COPY --from=builder /usr/bin/caddy /usr/bin/caddy
