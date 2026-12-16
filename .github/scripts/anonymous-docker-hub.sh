#!/bin/sh
# Pull from Docker Hub without the runner's own login, which Docker Hub has
# refused. Prints which registries had a login, never the login itself.
set -u
config=${DOCKER_CONFIG:-$HOME/.docker}/config.json
if [ -f "$config" ]; then
	echo "registries with a login: $(jq -r '[(.auths // {} | keys[]), (.credHelpers // {} | keys[])] | join(" ")' "$config")"
	echo "credential store: $(jq -r '.credsStore // "none"' "$config")"
fi
docker logout >/dev/null 2>&1 || true
docker logout docker.io >/dev/null 2>&1 || true
docker logout https://index.docker.io/v1/ >/dev/null 2>&1 || true
docker info --format 'mirrors: {{.RegistryConfig.Mirrors}}'
