#!/bin/sh
# Compatibility for the original trusted four-slot image. The changes live in
# /run only. Refuse to replace local customizations or touch a running job.
set -eu
control=/usr/local/libexec/spot-ci-runner/control
if ! echo "0b700ec67a755a8faaff11190a5c3b0c883ec7c6e55d49c9fef21b3cad6d7595  $control" | sha256sum --check --status; then
    exec "$control" ready
fi
jobs=$(ls -A /var/lib/spot-ci-runner/jobs)
test -z "$jobs"
test -f /etc/spot-ci-runner/trusted-four-slot
echo "5e602a016aa5cdc8cbd70297d70849add14fb99a4aa2ecd90ac96843de104ff1  /etc/systemd/system/spot-ci-runner@.service.d/trusted.conf" | sha256sum --check --status
echo "1c1cc9276e711ade04e22cdca0d3cffb0e60037e267faff3dc2644126aca7500  /etc/systemd/system/spot-ci-runner@.service" | sha256sum --check --status
dir=/run/systemd/system/spot-ci-runner@.service.d
install -d -m 0755 "$dir"
echo "209765a4324932d4588ebbc77e215aae5921d5db4c150b0e40012472291a446d  /usr/local/libexec/spot-ci-runner/job-started" | sha256sum --check --status
install -d -m 0755 /run/spot-ci-trusted-hook
install -m 0755 /usr/local/libexec/spot-ci-runner/job-started /run/spot-ci-trusted-hook/job-started.sh
printf '[Service]\nEnvironment=ACTIONS_RUNNER_HOOK_JOB_STARTED=/run/spot-ci-trusted-hook/job-started.sh\nRestrictSUIDSGID=no\n' > "$dir/90-trusted-tar.conf"
systemctl daemon-reload
test "$(systemctl show -p NoNewPrivileges --value spot-ci-runner@1.service)" = yes
test "$(systemctl show -p RestrictSUIDSGID --value spot-ci-runner@1.service)" = no
