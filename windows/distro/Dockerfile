# The htc-fleet WSL distribution's root file system, from binaries that
# "make windows" built into its context, bin/windows/distro:
#
#   docker build --platform linux/amd64 -f windows/distro/Dockerfile \
#       --output type=tar,dest=bin/windows/htc-fleet-wsl.tar bin/windows/distro
#
# htc-wsl imports it with wsl --import. The link installs htc-zygote from
# /usr/lib/htc-wsl/htc-zygote once the settings from Windows arrive in
# /etc/htc-zygote/config.d. With libpam-systemd, root's systemd session starts,
# which WSL waits 10 seconds for. WSL links /etc/localtime to Windows' time
# zone in tzdata.
FROM docker.io/library/debian:trixie
RUN apt-get update \
    && apt-get install -y --no-install-recommends systemd systemd-sysv systemd-resolved libpam-systemd dbus dbus-user-session ca-certificates \
        docker.io nftables iproute2 procps tzdata unattended-upgrades \
    && rm -rf /var/lib/apt/lists/* \
    && systemctl enable docker.service \
    && systemctl mask systemd-networkd-wait-online.service \
    && install -d -m 755 /usr/lib/htc-wsl /etc/htc-zygote/config.d
COPY --chmod=0644 wsl.conf /etc/wsl.conf
COPY --chmod=0644 htc-zygote.conf /etc/htc-zygote/htc-zygote.conf
COPY --chmod=0644 10-wsl.conf /etc/htc-zygote/config.d/10-wsl.conf
COPY --chmod=0644 20auto-upgrades /etc/apt/apt.conf.d/20auto-upgrades
COPY --chmod=0755 htc-zygote htc-wsl-link /usr/lib/htc-wsl/
COPY --chmod=0644 LICENSE /usr/share/doc/htc-wsl/copyright
