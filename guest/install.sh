#!/bin/bash
# Run once on a clean Ubuntu image with its cloud agent already installed.
set -euo pipefail
trusted=false
skip_dependencies=false
while (( $# > 0 )); do
    case $1 in
        --trusted-four-slot) trusted=true ;;
        --skip-dependencies) skip_dependencies=true ;;
        --) shift; break ;;
        *) break ;;
    esac
    shift
done
if [[ $EUID != 0 || $# != 2 || ! -f $1 || ! $2 =~ ^[[:xdigit:]]{64}$ ]]; then
    echo 'usage (as root): guest/install.sh [--trusted-four-slot] [--skip-dependencies] RUNNER_TARBALL SHA256' >&2
    exit 2
fi
base=$(cd -- "$(dirname -- "$0")" && pwd)
seed=/opt/spot-ci-runner/seed
config=/etc/spot-ci-runner
unit_dir=/etc/systemd/system
tmpfiles=/etc/tmpfiles.d/spot-ci-runner.conf
accounts=(spot-ci-runner)
if $trusted; then
    accounts=(spot-ci-runner-{1..4})
    getent group docker >/dev/null
fi
if [[ -e $seed || -e $config/trusted-four-slot || -e $unit_dir/spot-ci-runner@.service ]]; then
    echo 'Expected a clean image. Existing seed or unit detected.' >&2
    exit 1
fi
for account in "${accounts[@]}"; do
    if getent passwd "$account" >/dev/null || getent group "$account" >/dev/null; then
        echo 'Expected a clean image. Existing account or group detected.' >&2
        exit 1
    fi
done
printf '%s  %s\n' "$2" "$1" | sha256sum --check --strict
if ! $skip_dependencies; then
    apt-get update
    DEBIAN_FRONTEND=noninteractive apt-get install -y age bash ca-certificates coreutils git procps util-linux
fi
for account in "${accounts[@]}"; do
    useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$account"
    if $trusted; then
        usermod --append --groups docker "$account"
    fi
done
install -d -m 0755 "$seed" /usr/local/libexec/spot-ci-runner
tar --extract --gzip --file "$1" --directory "$seed" --no-same-owner --no-same-permissions
if ! $skip_dependencies; then
    "$seed/bin/installdependencies.sh"
fi
install -m 0755 "$base/control" "$base/run" /usr/local/libexec/spot-ci-runner/
install -m 0755 "$base/job-started" /usr/local/libexec/spot-ci-runner/job-started.sh
install -m 0644 "$base/spot-ci-runner@.service" "$unit_dir/"
if $trusted; then
    install -d -m 0755 "$config" "$unit_dir/spot-ci-runner@.service.d"
    install -m 0644 /dev/null "$config/trusted-four-slot"
    for slot in {1..4}; do
        printf 'ADMIN_WEB_TEST_PORT=%s\n' "$((18642 + slot))" > "$config/slot-$slot.env"
    done
    install -m 0644 "$base/spot-ci-runner-trusted.conf" "$unit_dir/spot-ci-runner@.service.d/trusted.conf"
    # Runner.Listener requires read access to every ancestor of its work directory.
    sed -e '/^d \/var\/cache\/spot-ci-runner /d' -e 's/ 0711 root root / 0755 root root /' \
        "$base/spot-ci-runner.conf" > "$tmpfiles"
else
    install -m 0644 "$base/spot-ci-runner.conf" "$tmpfiles"
fi
systemd-tmpfiles --create "$tmpfiles"
systemctl daemon-reload
if $trusted; then
    /usr/local/libexec/spot-ci-runner/control capacity
else
    /usr/local/libexec/spot-ci-runner/control ready
fi
