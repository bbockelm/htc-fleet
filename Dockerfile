# htc-fleetd, from binaries that are already built:
#
#   make zygote dev-update web
#   make fleetd-files GOOS=linux GOARCH=arm64
#   docker build --platform linux/arm64 -t htc-fleetd .
#
# bin/zygote/packages holds the packages of htc-zygote that machines may
# install, if "make stage-packages" put them there. createrepo_c and
# apt-ftparchive write the indexes of the repository of them.
FROM docker.io/library/debian:trixie-slim
ARG TARGETARCH
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git openssh-client createrepo-c apt-utils \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /var/lib/htc-fleetd --create-home --shell /usr/sbin/nologin htc-fleetd
COPY LICENSE /usr/share/doc/htc-fleetd/copyright
COPY keys/ci.pub keys/offline.pub /usr/share/htc-fleet/keys/
COPY bin/zygote/ bin/update.json /usr/share/htc-fleet/zygote/
COPY dist/files/linux-${TARGETARCH}/htc-fleetd /usr/sbin/htc-fleetd
USER 10001
VOLUME /var/lib/htc-fleetd
ENTRYPOINT ["/usr/sbin/htc-fleetd"]
CMD ["serve"]
