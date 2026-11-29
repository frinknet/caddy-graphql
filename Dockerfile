# ---------------------------------------------------------------------------
# Stage A: Aquire toybox, SSL certs, tzdata. No source dependency.
# ---------------------------------------------------------------------------
FROM caddy:2.11.9-builder-alpine AS build

RUN apk add --no-cache ca-certificates tzdata curl

ARG TARGETARCH
RUN case "${TARGETARCH}" in \
      "amd64") TOYBOX_ARCH="x86_64" ;; \
      "arm64") TOYBOX_ARCH="aarch64" ;; \
      *) echo "Unsupported arch: ${TARGETARCH}" && exit 1 ;; \
    esac \
    && mkdir -p /out/licenses/caddy /out/licenses/toybox \
    && curl -fsSL "https://codeberg.org/landley/toybox/raw/branch/master/LICENSE" -o /out/licenses/toybox/LICENSE \
    && curl -fsSL "https://landley.net/toybox/bin/toybox-${TOYBOX_ARCH}" -o /out/toybox \
    && chmod +x /out/toybox

# ---------------------------------------------------------------------------
# Stage B: Build caddy binary. Source-dependent, uses shared go cache.
# ---------------------------------------------------------------------------
WORKDIR /src

# The replace directive points at ../caddy-relay, so the sibling module has to
# be in the image at that path before any module command runs.
COPY caddy-relay /caddy-relay

# cache the module downloads separately from the source
COPY caddy-graphql/go.mod caddy-graphql/go.sum ./
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    go mod download

COPY caddy-graphql . .

# pick up any newly uncommented imports
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    go mod tidy

RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    --mount=type=cache,id=gobuild,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux \
    xcaddy build \
    --with github.com/frinknet/caddy-sqlite \
    --with github.com/frinknet/caddy-graphql \
    --replace github.com/frinknet/caddy-graphql=/src \
    --replace github.com/frinknet/caddy-relay=/caddy-relay \
    --output /out/caddy

# collect the licenses of caddy and every plugin linked into the binary
RUN --mount=type=cache,id=gomod,target=/go/pkg/mod \
    sh -euxc ' \
      GOMODCACHE=$(go env GOMODCACHE); \
      mkdir -p /out/licenses/caddy /out/licenses/plugins; \
      go version -m /out/caddy > /out/versions.txt; \
      for f in "$GOMODCACHE"/github.com/caddyserver/caddy/v2@*/LICENSE*; do \
        if [ -e "$f" ]; then cp -r "$f" /out/licenses/caddy/; fi; \
      done; \
      go version -m /out/caddy | awk '"'"'$1 == "dep" {print $2 "@" $3}'"'"' | while read -r modver; do \
        mod="${modver%@*}"; \
        escaped=$(printf "%s" "$modver" | sed '"'"'s/[A-Z]/!\L&/g'"'"'); \
        dir="$GOMODCACHE/$escaped"; \
        if [ -d "$dir" ]; then \
          pkg=$(printf "%s" "$mod" | tr / _); \
          dest="/out/licenses/plugins/$pkg"; \
          mkdir -p "$dest"; \
          for lf in "$dir"/LICENSE* "$dir"/NOTICE*; do \
            if [ -e "$lf" ]; then cp -r "$lf" "$dest/"; fi; \
          done; \
        fi; \
      done; \
      ls /out/licenses/plugins | wc -l';

# ---------------------------------------------------------------------------
# Stage C: Compose scratch image
# ---------------------------------------------------------------------------
FROM scratch

COPY --from=build /out/licenses            /usr/share/licenses
COPY --from=build /out/versions.txt        /usr/share/licenses/versions.txt
COPY --from=build /etc/ssl/certs           /etc/ssl/certs
COPY --from=build /usr/share/zoneinfo      /usr/share/zoneinfo
COPY --from=build /out/caddy               /bin/caddy
COPY --from=build /out/toybox              /bin/toybox
COPY              caddy-graphql/www       /srv/www

# populate toybox
RUN ["/bin/toybox", "sh", "-c", "cd /bin && for i in $(./toybox); do if [ \"$i\" != toybox ]; then ./toybox ln -s toybox \"$i\"; fi; done && test -L /bin/sh && test -L /bin/ls"]
RUN mkdir -p /etc/caddy /var/lib/caddy /var/cache/caddy /tmp && chmod 1777 /tmp

ENV PATH="/bin:/usr/bin:/usr/local/bin"
ENV XDG_CONFIG_HOME="/etc/caddy"
ENV XDG_DATA_HOME="/var/lib/caddy"
ENV XDG_CACHE_HOME="/var/cache/caddy"
ENV TMPDIR="/tmp"
ENV HOME="/tmp"

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD printf 'GET /config/ HTTP/1.1\r\nHost: 127.0.0.1:2019\r\nConnection: close\r\n\r\n' | /bin/toybox nc 127.0.0.1 2019 | /bin/toybox grep -q '200 OK'

EXPOSE 80 443 443/udp

WORKDIR /srv/www
ENTRYPOINT ["/bin/caddy"]
CMD ["run"]
