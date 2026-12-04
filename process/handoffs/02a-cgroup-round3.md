# Handoff 02a, round 3: drop `unsafe` from `internal/cgroup`

Mode: code. Same repo and rules as `02a-cgroup.md`; do not commit; touch only
`internal/cgroup/`.

`readFile` opens files with a raw `openat` through `unsafe.Pointer` so that the sweep
allocates nothing per pid. That was the brief's ask (round 2, item 4), and it was the
wrong ask: the sweep runs only on stop and kill, and CLAUDE.md requires a performance
choice to keep the code as simple. Lev approved the change.

1. Replace `readFile` with a plain read: `syscall.Open` on a string path, one
   `syscall.Read` into the caller's buffer, `syscall.Close` (or `os.Open` if you find it
   simpler; no `os.ReadFile`, which allocates the buffer). Paths become strings; build
   `/proc/<pid>/cgroup` with `strconv`, and drop the NUL-terminated byte slices and
   `atFDCWD`. No `unsafe` in `cgroup.go` (the test helpers may keep theirs).
2. Keep the error behavior: ENOENT and ESRCH from `/proc/<pid>/cgroup` mean the process
   is gone.
3. Rerun `BenchmarkSignal` and report ns and allocs per pid next to round 2's numbers
   (about 6 us and 8 to 9 allocations per sweep, flat). Update any comment or doc
   comment that states the old numbers or "allocates nothing".

Acceptance as before: as root on the test machine, `-race -count=3` and `GOMAXPROCS=1`;
gofmt, vet (both GOOS), staticcheck clean; the machine left clean. Report the diff size
and the benchmark.
