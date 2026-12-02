# Job Worker: Performance

The measurements behind "Performance" in the design ([design.md](design.md)), which gives
headline numbers and the plans for scale ("Next, at scale"). Each result that backs a design
choice says which. Words such as job, reader, terminate, and kill mean what "Terms" in the
design defines.

## Contents

- [Method](#method)
- [Streaming](#streaming)
- [Other paths](#other-paths)
- [Benchmarks in the repo](#benchmarks-in-the-repo)

## Method

All numbers are from the test box: GCP n2-standard-8 (Xeon at 2.80GHz, 4 cores, 8 threads),
Ubuntu 24.04, Linux 7.0, Go 1.27.1, grpc-go v1.85. MB/s is Go's (10^6 bytes); GiB is 2^30
bytes. cpu-ms/GiB is the process's user plus system time (getrusage), so it counts both ends
where both run in the process.

Unless marked otherwise, the numbers come from the repo benchmarks, run on 2026-12-06 as
root (the streaming, output, and signal code they measure has not changed since):
`go test -c`, then `sudo ./pkg.test -test.run '^$' -test.bench <name> -test.benchmem`,
`-test.count 10` (5 at `-cpu 8`), reported as the median, each run on an otherwise idle box
(no other test binary running during it). The flags differing from these are given with each
result.

## Streaming

`BenchmarkStream` (`server`) streams an ended job's 256 MiB output from the page cache, with
ML-DSA-87 certs and `SecP384r1MLKEM1024`, one connection per client, each reading into a 256
KiB buffer. gRPC and HTTP go through the real server, with the chunk or write size set on
its handler; HTTP opens one connection per stream, so its handshake is in the numbers. The
controls write the output in 256 KiB writes on a bare mTLS (same config) or TCP connection,
one per stream. `-cpu 2`, and `-cpu 8` with `-test.count 5`; each cell is MB/s, cpu-ms/GiB:

| Path | 1 stream, `-cpu 2` | 8 streams, `-cpu 2` | 1 stream, `-cpu 8` | 8 streams, `-cpu 8` |
|---|---|---|---|---|
| gRPC, 32764-byte chunks (ours) | 703, 2898 | 775, 2738 | 645, 6244 | 1540, 4731 |
| gRPC, 32768-byte chunks | 407, 5176 | 303, 7069 | 390, 10494 | 669, 12142 |
| gRPC, 1 MiB-4 chunks | 860, 2449 | 815, 2632 | 772, 4542 | 1750, 4264 |
| HTTP/1.1, 256 KiB writes (ours) | 1058, 1783 | 1641, 1311 | 1040, 1839 | 3725, 2133 |
| HTTP/1.1, 64 KiB writes | 896, 2140 | 1520, 1415 | 882, 2203 | 3594, 2268 |
| HTTP/1.1, 32 KiB writes | 765, 2514 | 1488, 1446 | 775, 2504 | 3351, 2428 |
| raw mTLS, 256 KiB writes | 1073, 1640 | 1719, 1250 | 1058, 1682 | 3975, 2027 |
| plain TCP, 256 KiB writes | 2675, 599 | 4032, 533 | 2716, 591 | 9501, 839 |

- HTTP against gRPC (`-cpu 2`): 2.1x the throughput at 0.48x the CPU for 8 streams, 1.5x at
  0.62x for 1. This backs the HTTP/1.1 output port.
- The HTTP rows back 256 KiB writes: more MB/s and fewer cpu-ms/GiB than 64 KiB and 32 KiB
  writes in every column.
- The 32768-byte row is the cliff behind `grpcChunk`: 4 bytes more than ours, and grpc-go
  takes the buffer from its 1 MiB pool, which it zeroes on every use. This backs 32764-byte
  gRPC chunks.
- Why gRPC costs more than raw mTLS: its codec copies, and it allocates about 1.1 GiB per
  GiB streamed. HTTP allocates about 2.9 MiB per GiB, mostly the TLS connection and the 256
  KiB write buffer.
- 1 MiB-4 gRPC chunks against ours: +22% MB/s and -15% CPU for 1 stream, +5% and -4% for 8
  (`-cpu 2`; +20% and -27%, +14% and -10% at `-cpu 8`), and a tenth of the allocations, but
  about 16x the memory per stalled stream (expected, not measured). The design keeps
  32764-byte chunks for now (see "Next, at scale" in [the design](design.md#next-at-scale)).
- At `-cpu 8`, spare CPUs add work, not throughput: 1 gRPC stream costs 6.2 cpu-s/GiB,
  against 2.9 at `-cpu 2` (4.6 with `GOGC=off`).

## Other paths

- cgroupfs writes (counted once, on 2026-12-04, not recounted; the create path has changed
  only in comments and error handling since): creating a job's cgroup takes 47 syscalls
  with 9 disks. `os.OpenFile` would add four per file, since it adds each kernfs fd (an fd
  for a cgroupfs file) to Go's poller. This backs writing cgroupfs
  files without `os.OpenFile`. Each write is open, write, close; one fd for all the `io.max`
  lines would save 16 more, not worth a second write path.
- `cgroup.kill` leaves no process for the sweep on a normal kill; each one that survives
  costs 6.0 us and 2 allocations (`BenchmarkSignal`, `cgroup`: the 100-process sweep minus
  the 10-process one, divided by 90).
- Publishing (`BenchmarkPublish`, `output`, GOMAXPROCS 8): a commit costs 16 ns with nobody
  waiting and allocates nothing; each parked reader it wakes adds 100 to 180 ns (102 at 1
  waiter, 105 per waiter at 64, 182 at 1024), all in the `close` (186 us for 1024). Each
  commit-and-wake cycle allocates one 112-byte channel, made by the first reader to wait.
  This backs waking all readers with one channel close.
- Pipe to file (`BenchmarkPipe`, `output`, `-test.benchtime 16384x`, 1 GiB per run): 1.85
  GiB/s with 64 KiB reads and 64 KiB producer writes, 853 cpu-ms/GiB counting the producer.
  64 KiB reads are 11% to 15% faster than 32 KiB, depending on the producer's write size (4
  KiB to 1 MiB); this backs 64 KiB pipe reads. The control without the file write runs at
  5.5 GiB/s and 183 cpu-ms/GiB, so the write to the page cache is two thirds of the time and
  three quarters of the CPU.
- Readers (`BenchmarkRead`, `output`, GOMAXPROCS 8): a 32764-byte `ReadAt` from the page
  cache (256 MiB file) runs at 7.4 GiB/s for 1 reader, 35 GiB/s for 8. Neither the pipe nor
  the readers allocate. This backs serving readers from the output file.
- An atomic `size` so readers that are behind skip `stream.mu` (measured once, on
  2026-12-02, with a change that is not in the repo): under 3% with 8 readers. This backs
  keeping `size` under `stream.mu`.
- Copies per output byte: pipe, writer buffer, page cache, read buffer, marshal buffer, gRPC
  write buffer, TLS; HTTP skips the two gRPC ones. TLS is pure Go, by choice, so every byte
  passes through the process.
- Memory per stream, expected from the buffer sizes, not measured: no benchmark measures it
  (see "Out of scope" in [the design](design.md#out-of-scope)). gRPC, a 32 KiB buffer idle
  and about 128 KiB stalled (buffer, encoded message, 64 KiB write quota); HTTP, its 256 KiB
  buffer; either way plus the kernel's socket buffer, up to 4 MiB.

## Benchmarks in the repo

All `-benchmem`, `-count 10` (5 at `-cpu 8`), reported as medians. To rerun one, as root on
Linux: build the package's test binary with `go test -c`, then run `sudo ./pkg.test
-test.run '^$' -test.bench <name> -test.benchmem -test.count 10`, adding the flags given
with the result: `-test.cpu 2` or `-test.cpu 8` (with `-test.count 5`) for a result marked
`-cpu 2` or `-cpu 8`, or `-test.benchtime 16384x`. The benchmarks:

- `output`: `BenchmarkPublish` at 0, 1, 64, and 1024 waiters; `BenchmarkPipe` to file and,
  as the control, to discard, at 4 KiB, 64 KiB, and 1 MiB producer writes and 32 and 64 KiB
  reads; `BenchmarkRead`, serial and parallel.
- `cgroup`: `BenchmarkSignal`, the sweep's cost per surviving process.
- `server`: `BenchmarkStream` at 1 and 8 streams: gRPC at 32764, 32768, and 1 MiB-4 byte
  chunks, HTTP at 256, 64, and 32 KiB writes, and the raw mTLS and plain TCP controls,
  reporting MB/s, cpu-ms/GiB, B/op, and allocs/op.
