#!/bin/sh
# demo.sh walks through the job worker on Linux, printing each command before it runs:
# build, dev certificates, the server (as root, through sudo), then the CLI as alice, bob,
# and admin. It stops the server at the end. Run it from the repo root: ./demo.sh
#
# A walkthrough for people, not part of the product: the server and CLI rely on no script.
set -eu

step() {
	printf '\n$ %s\n' "$*"
	"$@"
}

# show runs a command expected to fail, and shows its exit code instead of stopping.
show() {
	printf '\n$ %s\n' "$*"
	"$@" || printf '(exit %d)\n' "$?"
}

step go build -o bin/ ./cmd/...
[ -d certs/dev ] || step bin/certgen

sudo -v # ask for the password now, not in the background
printf '\n$ sudo bin/worker-server &\n'
sudo bin/worker-server &
server=$!
# On exit, stop the server, which stops its jobs and removes their cgroups.
trap 'sudo kill -TERM $server 2>/dev/null; wait $server' EXIT

# Wait for the server to answer: a status for an unknown job is NotFound once it is up.
i=0
until bin/worker status 0 2>&1 | grep -q NotFound; do
	i=$((i + 1))
	[ $i -lt 50 ] || { echo "server did not start" >&2; exit 1; }
	sleep 0.1
done

printf '\n# A job runs under a uid of its own, in a cgroup of its own.\n'
id=$(bin/worker start -- /bin/sh -c '/usr/bin/id; /bin/cat /proc/self/cgroup')
echo "job $id"
step bin/worker logs "$id"

printf '\n# Two clients stream the same job at once, over gRPC and over HTTP.\n'
id=$(bin/worker start -- /bin/sh -c \
	'for i in 1 2 3 4 5; do echo "tick $i"; /bin/sleep 1; done')
echo "job $id"
out=$(mktemp -d)
printf '\n$ bin/worker logs %s >grpc & bin/worker logs --http %s | tee http\n' "$id" "$id"
bin/worker logs "$id" >"$out/grpc" &
grpc=$!
bin/worker logs --http "$id" | tee "$out/http"
wait $grpc
step cmp "$out/grpc" "$out/http"
rm -r "$out"
step bin/worker status "$id"

printf '\n# Stop ends the job and everything it started; bob cannot see it, admin can.\n'
id=$(bin/worker start -- /bin/sh -c '/bin/sleep 1000 & /bin/sleep 1000')
echo "job $id"
step bin/worker status "$id"
show bin/worker --user bob status "$id"
step bin/worker --user admin stop "$id"
step bin/worker status "$id"
show bin/worker stop "$id"

printf '\n# Done; stopping the server.\n'
