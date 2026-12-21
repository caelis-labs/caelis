#!/usr/bin/env bash
set -euo pipefail

# Keep dependency-network diagnostics bounded and free of credentials.
for apt_host in archive.ubuntu.com security.ubuntu.com mirror.its.umich.edu github.com; do
  printf 'DNS %s\n' "$apt_host"
  timeout 8 getent ahostsv4 "$apt_host" || printf 'DNS lookup exit: %s\n' "$?"
done

apt_source="$(mktemp)"
trap 'rm -f "$apt_source"' EXIT
apt_source_options=(-o "Dir::Etc::sourcelist=$apt_source" -o "Dir::Etc::sourceparts=-")

# Select a mirror only after its signed update succeeds for every required pocket.
for apt_base in 'https://mirror.its.umich.edu/ubuntu' 'https://archive.ubuntu.com/ubuntu'; do
  printf 'Updating Ubuntu package indexes from %s\n' "$apt_base"
  for pocket in jammy jammy-updates jammy-security; do
    printf 'deb [signed-by=/usr/share/keyrings/ubuntu-archive-keyring.gpg] %s %s main universe\n' "$apt_base" "$pocket"
  done > "$apt_source"
  if sudo timeout --kill-after=5s 60s apt-get update "${apt_source_options[@]}" -o APT::Update::Error-Mode=any; then
    sudo apt-get install -y bubblewrap "${apt_source_options[@]}"
    exit 0
  fi
  printf 'Ubuntu package index update failed for %s\n' "$apt_base" >&2
done

printf 'All Ubuntu archive mirrors failed to update\n' >&2
exit 1
