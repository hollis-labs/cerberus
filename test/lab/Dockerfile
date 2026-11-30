# Cerberus rehearsal lab: a Linux host with systemd as PID 1 and a systemd user manager
# for a non-root operator, plus the toolchain the CI workflow (.github/workflows/ci.yml) uses.
# Nothing from the machine that builds it is mounted in; the source is copied in by test.sh.
FROM debian:trixie

ARG TARGETARCH
# Pinned to CI: setup-go reads go.mod (go 1.26.11); setup-node uses 22; golangci-lint-action v2.11.4.
ARG GO_VERSION=1.26.11
ARG GO_SHA256_arm64=6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e
ARG GO_SHA256_amd64=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec
ARG NODE_VERSION=22.23.5
ARG GOLANGCI_LINT_VERSION=2.11.4
ARG PG_MAJOR=17

ENV container=docker \
    DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8

RUN apt-get update && apt-get install -y --no-install-recommends \
      systemd systemd-sysv libpam-systemd dbus dbus-user-session \
      gnome-keyring libsecret-tools libsecret-1-0 \
      sqlite3 git make gcc libc6-dev ca-certificates curl xz-utils procps lsof iproute2 python3 less sudo tzdata \
      postgresql-${PG_MAJOR} \
    && apt-get clean && rm -rf /var/lib/apt/lists/*

# Go, from the official release archive, checksum-pinned.
RUN set -eu; arch="${TARGETARCH:-arm64}"; \
    case "$arch" in arm64) sum="$GO_SHA256_arm64";; amd64) sum="$GO_SHA256_amd64";; *) echo "unsupported arch $arch"; exit 1;; esac; \
    curl -fsSLo /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz"; \
    echo "${sum}  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; rm /tmp/go.tgz

# Node, from the official release archive, verified against its SHASUMS256.
RUN set -eu; arch="${TARGETARCH:-arm64}"; [ "$arch" = amd64 ] && narch=x64 || narch=arm64; \
    f="node-v${NODE_VERSION}-linux-${narch}.tar.xz"; \
    curl -fsSLo "/tmp/$f" "https://nodejs.org/dist/v${NODE_VERSION}/$f"; \
    curl -fsSLo /tmp/SHASUMS256.txt "https://nodejs.org/dist/v${NODE_VERSION}/SHASUMS256.txt"; \
    (cd /tmp && grep " $f\$" SHASUMS256.txt | sha256sum -c -); \
    tar -C /usr/local --strip-components=1 -xJf "/tmp/$f" --exclude CHANGELOG.md --exclude LICENSE --exclude README.md; \
    rm -f "/tmp/$f" /tmp/SHASUMS256.txt

# golangci-lint, the version CI pins, verified against its release checksums.
RUN set -eu; arch="${TARGETARCH:-arm64}"; v="$GOLANGCI_LINT_VERSION"; \
    f="golangci-lint-${v}-linux-${arch}.tar.gz"; base="https://github.com/golangci/golangci-lint/releases/download/v${v}"; \
    curl -fsSLo "/tmp/$f" "$base/$f"; curl -fsSLo /tmp/gl.sums "$base/golangci-lint-${v}-checksums.txt"; \
    (cd /tmp && grep " $f\$" gl.sums | sha256sum -c -); \
    tar -C /tmp -xzf "/tmp/$f"; install -m 0755 "/tmp/golangci-lint-${v}-linux-${arch}/golangci-lint" /usr/local/bin/; \
    rm -rf /tmp/golangci-lint-* /tmp/gl.sums

ENV PATH=/usr/local/go/bin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# The operator: a non-root user whose systemd user manager starts at boot (lingering).
# Debian already ships a system group named operator; the user gets its own group, uid=gid=1000.
RUN groupmod -n sysoperator operator && groupadd -g 1000 operator \
    && useradd --create-home --shell /bin/bash --uid 1000 --gid 1000 operator \
    && mkdir -p /var/lib/systemd/linger && touch /var/lib/systemd/linger/operator \
    && echo 'operator ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/operator && chmod 0440 /etc/sudoers.d/operator \
    && printf '%s\n' 'export XDG_RUNTIME_DIR=/run/user/$(id -u)' \
         'export DBUS_SESSION_BUS_ADDRESS=unix:path=$XDG_RUNTIME_DIR/bus' \
         'export PATH=/usr/local/go/bin:$HOME/go/bin:$PATH' >> ~operator/.profile \
    && install -d -o operator -g operator ~operator/go ~operator/.cache ~operator/lab-run

# PostgreSQL stands in for CI's postgres:17 service: role cerberus, database cerberus_test,
# trust auth on loopback only. No credential exists anywhere.
RUN set -eu; conf=/etc/postgresql/${PG_MAJOR}/main; \
    printf '%s\n' 'local all all trust' 'host all all 127.0.0.1/32 trust' 'host all all ::1/128 trust' > "$conf/pg_hba.conf"; \
    pg_ctlcluster ${PG_MAJOR} main start; \
    su postgres -c "createuser --superuser cerberus && createdb --owner cerberus cerberus_test"; \
    pg_ctlcluster ${PG_MAJOR} main stop

# Trim units that make no sense in a container; keep the user manager and logind.
RUN systemctl mask getty@tty1.service console-getty.service systemd-firstboot.service \
      systemd-udevd.service systemd-udevd-control.socket systemd-udevd-kernel.socket \
      systemd-remount-fs.service systemd-modules-load.service sys-kernel-debug.mount sys-kernel-tracing.mount \
    && systemctl enable postgresql.service \
    && systemctl set-default multi-user.target

COPY fidelity.sh /usr/local/lib/cerberus-lab/fidelity.sh
COPY in-container-test.sh /usr/local/lib/cerberus-lab/in-container-test.sh
COPY home-guard-probe.sh /usr/local/lib/cerberus-lab/home-guard-probe.sh
RUN chmod 0755 /usr/local/lib/cerberus-lab/*.sh

STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
