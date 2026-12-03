FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o /out/coop-net ./cmd/coop-net

FROM envoyproxy/envoy:v1.40.2@sha256:8de97e654644827d62afdbf7e1d3dc9fee01a8690d410dd1c63a30dc6b6cecbb
USER root
# Pin the complete added package closure; inherited libc/GMP/tinfo/CA versions
# come from the digest-pinned base. Missing versions fail the build, never float.
# Some of these come from jammy-updates, which keeps only each package's newest
# version. Only the dated snapshot serves indexes. The official archives can
# serve .deb files first, which apt verifies against the signed snapshot index.
RUN snapshot=https://snapshot.ubuntu.com/ubuntu/20261109T000000Z \
 && printf '%s\t%s\n' \
      https://archive.ubuntu.com/ubuntu/ 'priority:1 arch:amd64 type:deb' \
      https://ports.ubuntu.com/ubuntu-ports/ 'priority:1 arch:arm64 type:deb' \
      "$snapshot/" 'priority:2' > /etc/apt/gateway-mirrors \
 && printf 'deb mirror+file:/etc/apt/gateway-mirrors %s main\n' jammy jammy-updates > /etc/apt/sources.list \
 && apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
 && apt-get -o Acquire::Retries=3 install -y --no-install-recommends \
      apt=2.4.15ubuntu0.1 libapt-pkg6.0=2.4.15ubuntu0.1 \
      openssl=3.0.2-0ubuntu1.30 libssl3=3.0.2-0ubuntu1.30 \
      nftables=1.0.2-1ubuntu3.1 libnftables1=1.0.2-1ubuntu3.1 \
      libnftnl11=1.2.1-1build1 libmnl0=1.0.4-3build2 \
      libxtables12=1.8.7-1ubuntu5.2 libedit2=3.1-20210910-1build1 \
      libjansson4=2.13.1-1.1build3 libbsd0=0.11.5-1 libmd0=1.0.4-1build1 \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /ipc /private /observations \
 && chmod 0755 /ipc \
 && chown 65532:65532 /private /observations \
 && chmod 0700 /private /observations
COPY --from=build /out/coop-net /usr/local/bin/coop-net
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/coop-net"]
