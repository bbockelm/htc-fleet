# One image for every component of the release: HTCondor, the hook and the docker wrapper,
# the owner watcher and the firewall guard.
#
# htc-ccb and htc-ccb-vpn come from a golang-ccb release. Without CCB_VERSION the image has
# neither, and the release with the VPN does not work.
#   --build-arg CCB_VERSION=v1.2.3 --build-arg CCB_SHA256_ARM64=... --build-arg CCB_SHA256_AMD64=...

FROM docker.io/htcondor/execute@sha256:76efa5f4aa04936f2d8e322a45b68adbb8b22f681e9fef5c0c4e8a7c6aa1ae8b AS htcondor

FROM htcondor AS ccb
ARG TARGETARCH
ARG CCB_VERSION=
ARG CCB_SHA256_ARM64=
ARG CCB_SHA256_AMD64=
ARG CCB_URL=https://github.com/bbockelm/golang-ccb/releases/download
RUN set -eu; mkdir /ccb; \
    if [ -n "$CCB_VERSION" ]; then \
        case "$TARGETARCH" in arm64) sum=$CCB_SHA256_ARM64 ;; amd64) sum=$CCB_SHA256_AMD64 ;; *) exit 1 ;; esac; \
        name="htc-ccb_${CCB_VERSION}_linux_${TARGETARCH}"; \
        curl -fsSL --retry 3 -o /ccb.tar.gz "$CCB_URL/$CCB_VERSION/$name.tar.gz"; \
        echo "$sum  /ccb.tar.gz" | sha256sum -c -; \
        tar -xzf /ccb.tar.gz -C /ccb --strip-components=1 --no-same-owner "$name/htc-ccb" "$name/htc-ccb-vpn"; \
        chmod 755 /ccb/*; \
    fi

FROM htcondor
RUN dnf -y install --setopt=install_weak_deps=False iproute nftables skopeo && dnf clean all && rm -rf /var/cache/dnf
COPY --from=ccb /ccb/ /usr/local/bin/
COPY files/ /usr/local/lib/chtc-spark/
# The accounts that jobs run under get user numbers that nobody on the host has: the base
# image starts at 1000, which is the owner's.
RUN set -eu; \
    for n in $(seq 64); do \
        groupmod -g $((1900000000 + n)) "slot1_$n"; \
        usermod -u $((1900000000 + n)) -g "slot1_$n" "slot1_$n" 2>/dev/null; \
    done; \
    rm -f /etc/condor/config.d/01-ccb.conf; \
    printf 'LOCAL_CONFIG_DIR = /usr/share/condor/config.d, /etc/condor/config.d, /etc/chtc-spark/condor.d\n' >> /etc/condor/condor_config; \
    mkdir -m 700 /host; \
    rm -f /start.sh /update-config /update-secrets
CMD ["/usr/local/lib/chtc-spark/ep"]
