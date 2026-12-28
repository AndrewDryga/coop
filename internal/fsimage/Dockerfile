FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
# Compiler and shared-library inputs are fixed by both version and archive date.
# Nothing is installed on the host, and no project build context enters this image.
# The final image ships this stage's libc6, so the Go base's four glibc packages are
# pinned here too: a glibc fix need not wait for a new golang digest.
RUN rm -f /etc/apt/sources.list.d/* \
 && printf '%s\n' \
    'deb [check-valid-until=no] https://snapshot.debian.org/archive/debian/20261101T000000Z bookworm main' \
    'deb [check-valid-until=no] https://snapshot.debian.org/archive/debian-security/20261210T000000Z bookworm-security main' > /etc/apt/sources.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
    clang-16=1:16.0.6-15~deb12u1 libbpf-dev=1:1.1.2-0+deb12u1 \
    libelf-dev=0.188-2.1 zlib1g-dev=1:1.2.13.dfsg-1+deb12u1 \
    libc6=2.36-9+deb12u15 libc6-dev=2.36-9+deb12u15 \
    libc-bin=2.36-9+deb12u15 libc-dev-bin=2.36-9+deb12u15 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
# Retain runtime-library package inventory for scans of the final scratch image.
RUN mkdir -p /out/usr/local/libexec/coop-fs /out/usr/local/bin /out/usr/share/coop-fs /out/tmp /out/host-cgroup /out/host-bpf /out/state /out/run/dbus \
 && chmod 1777 /out/tmp \
 && CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o /out/usr/local/bin/coop-fs ./cmd/coop-fs \
 && /out/usr/local/bin/coop-fs unicode-table /out/usr/share/coop-fs/unicode.bin \
 && /out/usr/local/bin/coop-fs name-table internal/fsfilter/assets/names.h \
 && clang-16 -O2 -g -target bpfel -mcpu=v3 -I/usr/include/"$(gcc -print-multiarch)" -Wall -Werror \
    -c internal/fsfilter/assets/filter.c -o /out/usr/local/libexec/coop-fs/filter.o \
 && clang-16 -O2 -g -target bpfel -mcpu=v3 -I/usr/include/"$(gcc -print-multiarch)" -Wall -Werror -DCOOP_IOCTL_ATTRS \
    -c internal/fsfilter/assets/filter.c -o /out/usr/local/libexec/coop-fs/ioctl.o \
 && gcc -O2 -pthread -Wall -Werror internal/fsfilter/assets/loader.c -lbpf -lelf -lz -o /out/usr/local/libexec/coop-fs-kernel \
 && ldd /out/usr/local/libexec/coop-fs-kernel > /tmp/coop-fs-libraries \
 && ! grep -q 'not found' /tmp/coop-fs-libraries \
 && awk '/=> \// { print $3 } $1 ~ /^\// { print $1 }' /tmp/coop-fs-libraries \
    | while read -r library; do cp -L --parents "$library" /out/ || exit 1; done \
 && mkdir -p /out/etc /out/var/lib/dpkg \
 && cp -L /etc/os-release /etc/debian_version /out/etc/ \
 && dpkg-query -s libbpf1 libelf1 zlib1g libc6 > /out/var/lib/dpkg/status \
 && cp LICENSE /out/usr/share/coop-fs/LICENSE \
 && cp -L --parents /usr/share/doc/libbpf1/copyright /usr/share/doc/libelf1/copyright \
    /usr/share/doc/zlib1g/copyright /usr/share/doc/libc6/copyright /out/ \
 && cp internal/fsfilter/assets/loader.c internal/fsfilter/assets/filter.c internal/fsfilter/assets/shared.h \
    internal/fsfilter/assets/names.h /out/usr/share/coop-fs/

FROM scratch
COPY --from=build /out/ /
USER 0:0
ENTRYPOINT ["/usr/local/bin/coop-fs"]
