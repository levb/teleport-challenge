//go:build linux

// Package cgroup confines jobs in cgroup v2: it sets up the parent cgroup of all jobs,
// creates one cgroup per job with fixed limits, signals and kills every process in it, and
// waits for it to empty.
//
// The root must be directly under /sys/fs/cgroup, and that must be the cgroup v2 mount of
// the server's own cgroup namespace. Then /proc/<pid>/cgroup, which Signal reads to check
// that a process is in a job's cgroup, shows the same path as the one under the mount.
package cgroup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const mount = "/sys/fs/cgroup"

// DefaultRoot is the root that Setup takes outside tests.
const DefaultRoot = mount + "/jobworker"

// TODO: per-job limits, passed to Create, once the API takes them.
const (
	cpuMax    = "50000 100000" // half a CPU
	memoryMax = "536870912"    // 512 MiB
	ioBPS     = "52428800"     // 50 MiB/s, read and write, per disk
)

// Root is the parent cgroup of all jobs. The kernel updates a cgroup's cgroup.events file
// when the cgroup empties or freezes. Root watches that file for every job through one
// inotify instance (a file descriptor that reports changes to watched files), read by a
// dispatcher goroutine. Close stops the dispatcher.
//
// mu guards groups. No other lock is taken, and no IO or channel operation is done, while
// it is held.
type Root struct {
	path string
	// disks holds the device number (MAJ:MIN) of each disk that accepts an io.max limit.
	// It does not change after Setup.
	// TODO: a disk added after Setup is unlimited for every job; add its limit to running
	// jobs on the kernel's block device events (uevents). See "Out of scope" in
	// the design.
	disks []string

	// inotify is non-blocking and registered with Go's runtime poller, so a Read with no
	// events parks only the dispatcher goroutine, and Close wakes it.
	inotify *os.File
	// rc is inotify's raw connection; rc.Control lends the fd to a function that adds or
	// removes a watch. rc.Control holds a reference, so the fd is closed only after it
	// returns; Close waits for that, and a Control after Close fails.
	rc syscall.RawConn

	dispatcherDone chan struct{} // closed when the dispatcher exits
	dispatcherErr  error         // why it exited; written before dispatcherDone is closed

	mu sync.Mutex
	// groups maps a watch descriptor, which inotify_add_watch returns and each event
	// carries, to the group whose cgroup.events it watches.
	groups map[int32]*Group
}

// Setup prepares the cgroup at path as the parent of all jobs and starts reading cgroup
// events; the caller must Close the Root. path must be directly under /sys/fs/cgroup, with
// a base name that starts with "jobworker".
//
// Setup fails if /sys/fs/cgroup is not the host's root cgroup, as inside a container.
// Otherwise it enables the cpu, memory, and io controllers for the children of
// /sys/fs/cgroup, creates path if needed, and enables the same controllers for path's
// children. It fails if path already has child cgroups: an earlier run left them, and
// their jobs may still run, under uids that new jobs would reuse.
//
// To find the disks that can be limited, Setup writes an unlimited io.max line for each
// disk in /sys/block to path's own io.max. It returns the device numbers (MAJ:MIN) of the
// disks that rejected the line, for the caller to log, and fails if none accepted it.
//
// A Setup that fails removes path again if it created it.
func Setup(path string) (r *Root, skipped []string, err error) {
	if err := checkRoot(path); err != nil {
		return nil, nil, err
	}
	if err := checkHostRoot(mount); err != nil {
		return nil, nil, err
	}
	// This changes the host's root cgroup, and the change outlives the server. A controller
	// that is already enabled stays as it is: Ubuntu 24.04 enables cpu and memory, so there
	// this adds io. On a systemd host, a unit with Delegate=cpu memory io would be cleaner.
	// See "Out of scope" in the design.
	if err := write(mount+"/cgroup.subtree_control", "+cpu +memory +io"); err != nil {
		// The host may lack one of the three, so the error lists what it has.
		offered, _ := os.ReadFile(mount + "/cgroup.controllers")

		return nil, nil, fmt.Errorf("%w (the host offers: %s)", err, bytes.TrimSpace(offered))
	}

	err = os.Mkdir(path, 0o755)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, nil, fmt.Errorf("cgroup: %w", err)
	}
	created := err == nil
	r, skipped, err = openRoot(path)
	if err != nil && created {
		// A root that was already there stays: it is not Setup's to remove.
		if rerr := unix.Rmdir(path); rerr != nil {
			err = errors.Join(err, fmt.Errorf("cgroup: rmdir %s: %w", path, rerr))
		}
	}

	return r, skipped, err
}

// openRoot is the part of Setup that follows the creation of the cgroup at path. On error
// it returns no Root and no disks, and leaves the cgroup for Setup to remove.
func openRoot(path string) (r *Root, skipped []string, err error) {
	// cgroup.kill needs Linux 5.14. It is the newest kernel feature this package uses, so
	// checking for it covers the others. Without it, writes to cgroup.kill fail with
	// ENOENT, which the package reads as "cgroup removed": Kill would freeze the job,
	// skip the kill, and report success, leaving the job frozen and alive.
	if _, err := os.Stat(path + "/cgroup.kill"); err != nil {
		return nil, nil, fmt.Errorf("cgroup: needs Linux 5.14+ for cgroup.kill: %w", err)
	}
	if err := checkEmpty(path); err != nil {
		return nil, nil, err
	}
	if err := write(path+"/cgroup.subtree_control", "+cpu +memory +io"); err != nil {
		return nil, nil, err
	}

	disks, skipped, err := setupRootIOMax(path, "/sys/block")
	if err != nil {
		return nil, nil, err
	}
	if len(disks) == 0 {
		return nil, nil, fmt.Errorf("cgroup: no disk takes io.max (rejected: %s)", strings.Join(skipped, ", "))
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, nil, fmt.Errorf("cgroup: inotify: %w", err)
	}
	in := os.NewFile(uintptr(fd), "inotify")
	rc, err := in.SyscallConn()
	if err != nil {
		in.Close()

		return nil, nil, fmt.Errorf("cgroup: inotify: %w", err)
	}
	r = &Root{
		path:           path,
		disks:          disks,
		inotify:        in,
		rc:             rc,
		dispatcherDone: make(chan struct{}),
		groups:         make(map[int32]*Group),
	}
	go r.dispatch()

	return r, skipped, nil
}

// checkEmpty returns an error naming the child cgroups of path, if it has any.
// TODO: kill leftovers and remove each once empty, instead of refusing to start. See
// "Out of scope" in the design.
func checkEmpty(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("cgroup: %w", err)
	}
	var left []string
	for _, e := range entries {
		if e.IsDir() {
			left = append(left, e.Name())
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("cgroup: %s has cgroups left by an earlier run, %s: write 1 to each one's cgroup.kill, then remove it",
			path, strings.Join(left, ", "))
	}

	return nil
}

// checkRoot returns an error unless path can be the root: directly under the mount, and
// named jobworker*, so that a typo cannot point the server at a cgroup the host uses, such
// as system.slice.
func checkRoot(path string) error {
	if filepath.Clean(path) != path || filepath.Dir(path) != mount ||
		!strings.HasPrefix(filepath.Base(path), "jobworker") {
		return fmt.Errorf("cgroup: root %q: must be %s/jobworker*", path, mount)
	}

	return nil
}

// checkHostRoot returns an error unless the cgroup mounted at mnt is the host's root
// cgroup. The real root cgroup is the only one without a cgroup.events file, so the root
// that a cgroup namespace shows, as in a container, has it. There Setup's first write
// fails with a bare EBUSY; this says what is wrong instead. If it cannot tell whether the
// file exists, it returns that error.
func checkHostRoot(mnt string) error {
	_, err := os.Stat(mnt + "/cgroup.events")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cgroup: %w", err)
	}

	return fmt.Errorf("cgroup: %s is not the host's root cgroup (inside a container?): run on the host", mnt)
}

// setupRootIOMax reads the disks in sysBlock (/sys/block outside tests) and writes an
// unlimited io.max line for each to the cgroup at root. It returns the device numbers
// (MAJ:MIN) of the disks that accepted it, on which jobs can be limited, and of those that
// rejected it.
// TODO: this resets an operator's io.max cap on the root at every start; probe each disk
// in a temporary child cgroup instead.
func setupRootIOMax(root, sysBlock string) (limitable, rejected []string, err error) {
	devs, err := filepath.Glob(sysBlock + "/*/dev")
	if err != nil {
		return nil, nil, fmt.Errorf("cgroup: %w", err)
	}
	for _, d := range devs {
		b, err := os.ReadFile(d)
		if err != nil {
			return nil, nil, fmt.Errorf("cgroup: %w", err)
		}
		dev := strings.TrimSpace(string(b))
		if write(root+"/io.max", dev+" rbps=max wbps=max") != nil {
			rejected = append(rejected, dev)

			continue
		}
		limitable = append(limitable, dev)
	}

	return limitable, rejected, nil
}

// dispatch reads inotify events and wakes the waiters of the groups they belong to, until
// the instance is closed or a read fails.
func (r *Root) dispatch() {
	defer close(r.dispatcherDone)
	// A read returns as many whole events as fit and leaves the rest queued. An event on a
	// watched file carries no name, so it is 16 bytes, and 4096 holds 256 of them.
	var buf [4096]byte
	for {
		n, err := r.inotify.Read(buf[:])
		if err != nil {
			r.dispatcherErr = err

			return
		}
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			wd := int32(binary.NativeEndian.Uint32(buf[off:]))
			mask := binary.NativeEndian.Uint32(buf[off+4:])
			off += unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buf[off+12:]))
			if mask&unix.IN_Q_OVERFLOW != 0 {
				// Not tested: an overflow needs more than
				// fs.inotify.max_queued_events (16384) events queued at once.
				r.wakeAll()

				continue
			}
			r.mu.Lock()
			g := r.groups[wd]
			r.mu.Unlock()
			if g != nil {
				g.changed.notify()
			}
		}
	}
}

// wakeAll wakes the waiters of every group, after the kernel's event queue overflowed and
// events were lost.
func (r *Root) wakeAll() {
	r.mu.Lock()
	all := slices.Collect(maps.Values(r.groups))
	r.mu.Unlock()
	for _, g := range all {
		g.changed.notify()
	}
}

// Close stops reading events and waits for the dispatcher to exit; a Wait in progress then
// returns an error wrapping os.ErrClosed. Close removes the root cgroup if no job cgroup is
// left in it. Otherwise both stay, and the next Setup fails and names the job cgroups. If
// the dispatcher had already stopped on a read error, Close returns that error too.
func (r *Root) Close() error {
	err := r.inotify.Close()
	<-r.dispatcherDone
	if derr := r.dispatcherErr; !errors.Is(derr, os.ErrClosed) {
		err = errors.Join(err, fmt.Errorf("event dispatcher: %w", derr))
	}
	// EBUSY: job cgroups are left. ENOENT: an earlier Close removed it.
	if rerr := unix.Rmdir(r.path); rerr != nil && rerr != unix.EBUSY && rerr != unix.ENOENT {
		err = errors.Join(err, fmt.Errorf("rmdir %s: %w", r.path, rerr))
	}
	if err != nil {
		return fmt.Errorf("cgroup: %w", err)
	}

	return nil
}

// Group is the cgroup of one job, made by Root.Create and removed by Root.Remove. Its
// methods are safe for concurrent use, except as FD says.
type Group struct {
	path           string
	member         []byte          // the content of /proc/<pid>/cgroup for a process in this cgroup
	disks          []string        // the Root's, immutable
	dispatcherDone <-chan struct{} // the Root's: closed when its dispatcher exits
	wd             int32
	dir            *os.File

	changed notifier // notified on each event for the cgroup, and by Root.Remove
}

// notifier wakes every goroutine waiting on it, each time notify is called. A waiter must
// take the channel from wait before it checks the state it waits for, and the caller of
// notify must change that state before calling it; then no change goes unseen.
type notifier struct {
	mu sync.Mutex
	ch chan struct{} // nil until a waiter asks; closed and cleared by notify
}

// wait returns a channel that notify closes.
func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}

	return n.ch
}

// notify wakes every goroutine waiting on a channel from wait.
func (n *notifier) notify() {
	n.mu.Lock()
	ch := n.ch
	n.ch = nil
	n.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// Create creates the cgroup name under r, writes its limits, opens it for FD, and watches
// its events. name must be a single path element.
// If the cgroup exists, the error wraps os.ErrExist and the cgroup is not touched. On error
// nothing is left behind.
func (r *Root) Create(name string) (*Group, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\n") {
		return nil, fmt.Errorf("cgroup: invalid name %q", name)
	}
	path := r.path + "/" + name
	if err := os.Mkdir(path, 0o755); err != nil {
		return nil, fmt.Errorf("cgroup: %w", err)
	}
	g := &Group{
		path:           path,
		member:         []byte("0::" + strings.TrimPrefix(path, mount) + "\n"),
		disks:          r.disks,
		dispatcherDone: r.dispatcherDone,
	}

	fail := func(err error) (*Group, error) {
		if rerr := unix.Rmdir(path); rerr != nil {
			err = errors.Join(err, fmt.Errorf("cgroup: rmdir %s: %w", path, rerr))
		}

		return nil, err
	}

	if err := write(path+"/cpu.max", cpuMax); err != nil {
		return fail(err)
	}
	if err := write(path+"/memory.max", memoryMax); err != nil {
		return fail(err)
	}
	if err := write(path+"/memory.swap.max", "0"); err != nil {
		return fail(err)
	}
	// An OOM kill takes every process in the cgroup, so it ends the job, not one process
	// of it.
	if err := write(path+"/memory.oom.group", "1"); err != nil {
		return fail(err)
	}
	if err := g.limitIO(ioBPS); err != nil {
		return fail(err)
	}
	dir, err := os.Open(path)
	if err != nil {
		return fail(fmt.Errorf("cgroup: %w", err))
	}
	events := path + "/cgroup.events"
	var wd int
	var watchErr error
	if err := r.rc.Control(func(fd uintptr) {
		wd, watchErr = unix.InotifyAddWatch(int(fd), events, unix.IN_MODIFY)
	}); err != nil {
		watchErr = err // the Root is closed
	}
	if watchErr != nil {
		dir.Close()

		return fail(fmt.Errorf("cgroup: watch %s: %w", events, watchErr))
	}
	g.dir = dir
	g.wd = int32(wd)
	r.mu.Lock()
	r.groups[g.wd] = g
	r.mu.Unlock()

	return g, nil
}

// limitIO writes bps as the read and write limit of each disk to g's io.max, one write per
// disk. A disk gone since Setup is skipped.
// A job spreading IO over N disks gets N times the limit; cgroup v2 has no limit across
// disks. See "Out of scope" in the design.
func (g *Group) limitIO(bps string) error {
	var errs []error
	for _, d := range g.disks {
		if err := write(g.path+"/io.max", d+" rbps="+bps+" wbps="+bps); err != nil && !errors.Is(err, unix.ENODEV) {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// FD returns a descriptor of the cgroup's directory, for SysProcAttr.CgroupFD with
// UseCgroupFD, which starts a process directly in the cgroup. Do not use it during or
// after Root.Remove, which closes it: the number can be reused at once, for example for
// another job's cgroup, and a process started with it would land there.
func (g *Group) FD() int {
	return int(g.dir.Fd())
}

// Signal sends sig to every process in the cgroup. For each pid it opens a pidfd (a file
// descriptor for a process, which keeps referring to that process even if its pid is
// reused), checks that the process is still in the cgroup, and signals it through the
// pidfd. So a pid that another process has reused is never signalled. A process forked
// during the call may miss the signal. A cgroup removed before or during the call was
// empty, so Signal returns nil.
func (g *Group) Signal(sig unix.Signal) error {
	procs, err := os.ReadFile(g.path + "/cgroup.procs")
	if gone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cgroup: %w", err)
	}
	var errs []error
	buf := make([]byte, len(g.member)+1)
	for line := range bytes.Lines(procs) {
		pid, err := strconv.Atoi(string(bytes.TrimSuffix(line, []byte("\n"))))
		if err != nil {
			errs = append(errs, fmt.Errorf("cgroup: %s/cgroup.procs: %w", g.path, err))

			continue
		}
		if err := g.signal(pid, sig, buf); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// signal sends sig to pid if, once its pidfd is open, the process is in g. buf is scratch
// space one byte longer than g.member, so that a file with more in it cannot match. A
// process that has exited is not an error.
func (g *Group) signal(pid int, sig unix.Signal, buf []byte) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if err == unix.ESRCH {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cgroup: pidfd_open %d: %w", pid, err)
	}
	defer unix.Close(fd)
	n, err := readFile("/proc/"+strconv.Itoa(pid)+"/cgroup", buf)
	if err == unix.ENOENT || err == unix.ESRCH {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cgroup: /proc/%d/cgroup: %w", pid, err)
	}
	if !bytes.Equal(buf[:n], g.member) {
		return nil
	}
	if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil && err != unix.ESRCH {
		return fmt.Errorf("cgroup: signal %d: %w", pid, err)
	}

	return nil
}

// Kill kills every process in the cgroup. It freezes the cgroup, so that no process can
// fork, writes cgroup.kill, then sends SIGKILL to each process with Signal, to catch a
// process whose main thread has exited, which cgroup.kill skips. A child caught mid-fork
// can miss both; Wait finishes the kill. If the freeze fails, Kill still writes
// cgroup.kill and signals. A cgroup removed before or during the call was empty, so Kill
// returns nil.
//
// TODO: lift cpu.max and io.max after the freeze, so that rare or malicious jobs die
// sooner: one with many direct writes queued under io.max, or thousands of processes
// under cpu.max. See "Out of scope" in the design.
func (g *Group) Kill() error {
	ferr := write(g.path+"/cgroup.freeze", "1")
	err := write(g.path+"/cgroup.kill", "1")
	if err == nil {
		err = g.Signal(unix.SIGKILL)
	}
	if gone(ferr) || gone(err) {
		return nil
	}

	return errors.Join(ferr, err)
}

// Wait returns nil once the cgroup is empty or removed, ctx.Err() when ctx ends, or an
// error wrapping os.ErrClosed once the Root's event dispatcher stops, because the Root is
// closed or an inotify read failed. Only Kill freezes the cgroup, and each time the cgroup
// reports itself frozen, Wait runs Kill again. By then no process can fork, and a child
// that the first Kill caught mid-fork is frozen too, so this Kill finds every process. A
// frozen cgroup sends no further event, so nothing would wake Wait to retry a failed Kill:
// Wait returns its error.
func (g *Group) Wait(ctx context.Context) error {
	events := g.path + "/cgroup.events"
	var buf [64]byte
	for {
		ch := g.changed.wait()
		n, err := readFile(events, buf[:])
		if gone(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cgroup: read %s: %w", events, err)
		}
		ev := buf[:n]
		if bytes.Contains(ev, []byte("populated 0\n")) {
			return nil
		}
		if bytes.Contains(ev, []byte("frozen 1\n")) {
			if err := g.Kill(); err != nil {
				return err
			}
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-g.dispatcherDone:
			return fmt.Errorf("cgroup: wait for %s: root closed: %w", g.path, os.ErrClosed)
		}
	}
}

// Remove removes g's cgroup, which must be empty, stops watching it (on cgroupfs, rmdir
// does not remove the inotify watch), wakes its waiters, and closes the descriptor FD
// returns. After an error the cgroup is unchanged and Remove may be called again.
func (r *Root) Remove(g *Group) error {
	// unix.Rmdir, not os.Remove, which tries unlink first: a wasted syscall here.
	if err := unix.Rmdir(g.path); err != nil {
		return fmt.Errorf("cgroup: rmdir %s: %w", g.path, err)
	}
	// Delete from the map before removing the watch. Once the watch is gone, the kernel
	// may give its watch descriptor to a new group, whose entry a later delete would drop.
	// (inotify hands out descriptors cyclically, so that needs the IDs to wrap first; the
	// order costs nothing.)
	r.mu.Lock()
	delete(r.groups, g.wd)
	r.mu.Unlock()
	// Control fails only once the Root is closed, which leaves no watches to remove.
	r.rc.Control(func(fd uintptr) { unix.InotifyRmWatch(int(fd), uint32(g.wd)) })
	g.changed.notify()
	g.dir.Close() // a directory opened read-only has nothing to flush

	return nil
}

// readFile reads the file at path into buf with one read and returns the number of bytes
// read. An error is a bare unix.Errno.
func readFile(path string, buf []byte) (int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	n, err := unix.Read(fd, buf)
	unix.Close(fd)
	if err != nil {
		return 0, err
	}

	return n, nil
}

// write writes value to the existing cgroupfs file at path in a single write call, which
// the kernel takes as one command. It opens the file with unix.Open, not os.OpenFile,
// which would register it with Go's runtime poller at a cost of four more syscalls.
//
// Create takes 47 syscalls with 9 disks; skipping idle loop devices and
// opening files outside Go's poller would cut that. See "Other paths" in
// docs/performance.md.
func write(path, value string) error {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("cgroup: open %s: %w", path, err)
	}
	_, err = unix.Write(fd, []byte(value))
	unix.Close(fd) // the kernel acts on the write; close has nothing to report
	if err != nil {
		return fmt.Errorf("cgroup: write %q to %s: %w", value, path, err)
	}

	return nil
}

// gone reports whether err means that the cgroup being read or written was removed, and
// so was empty, since only an empty cgroup can be removed. Such an error is ENOENT from an
// open, or ENODEV from a read or write through a descriptor opened before the removal.
func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODEV)
}
