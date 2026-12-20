# The release's image with the hardware replaced: a simulated GPU, an owner whose GPU
# processes are listed in a file, and a VPN driver that fails.
ARG IMAGE
FROM ${IMAGE}
COPY nvidia-smi /usr/bin/nvidia-smi
COPY htc-ccb htc-ccb-vpn /usr/local/bin/
COPY 99-test.conf /etc/condor/config.d/99-test.conf
COPY registries.conf /etc/containers/registries.conf
# The federation that e2e.sh starts, whose certificate nobody knows
ENV HTC_EP_FEDERATION=25.1.2.3:8444 PELICAN_TLSSKIPVERIFY=true
RUN : > /usr/local/lib/htc-ep/gpu-args
