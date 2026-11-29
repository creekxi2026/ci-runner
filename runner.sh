#!/bin/sh
set -eu
n=0
while [ ! -e /tmp/ci-network-ready ]; do
 n=$((n+1)); [ "$n" -lt 120 ] || exit 1
 sleep 1
done
# The read-only image stays immutable; each job has a private disposable disk.
if [ ! -f /home/runner/.ci-workspace-ready ]; then
 cp -a /opt/actions-runner/. /home/runner/
fi
# Persistent dependency cache (Go, npm, pip, Jest) or offline toolcache only.
if [ "${CI_DEPENDENCY_CACHE:-}" = 1 ]; then
 . /opt/ci/cache-env.sh
else
 export RUNNER_TOOL_CACHE=/home/runner/_work/_tool
 /opt/ci/toolcache-init.sh "$RUNNER_TOOL_CACHE"
fi
# Atomic assignment gate shared with the controller's idle cancellation check.
# Job-writable metadata is advisory only; the controller enforces lifetime.
cat > /tmp/ci-job-started.sh <<'HOOK'
#!/bin/sh
set -eu
mkdir /tmp/ci-job-claimed
HOOK
chmod 700 /tmp/ci-job-started.sh
export ACTIONS_RUNNER_HOOK_JOB_STARTED=/tmp/ci-job-started.sh
cd /home/runner
exec ./run.sh
