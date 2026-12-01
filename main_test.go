// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The shared isolation root is private and ours; run roots of dead processes
// are removed, live ones kept.
func TestMakeRunRoot(t *testing.T) {
	work := t.TempDir()
	iso := filepath.Join(work, fmt.Sprintf("artex-bridge-%d", os.Getuid()))
	if err := os.MkdirAll(filepath.Join(iso, "run-999999-stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(iso, fmt.Sprintf("run-%d-live", os.Getpid()))
	if err := os.Mkdir(live, 0o700); err != nil {
		t.Fatal(err)
	}
	gotIso, run, err := makeRunRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	if gotIso != iso || !strings.HasPrefix(filepath.Base(run), fmt.Sprintf("run-%d-", os.Getpid())) || filepath.Dir(run) != iso {
		t.Fatalf("roots %q %q", gotIso, run)
	}
	if st, err := os.Stat(iso); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("isolation root mode %v (err %v)", st.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(iso, "run-999999-stale")); !os.IsNotExist(err) {
		t.Fatal("stale run root of a dead process was kept")
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal("run root of a live process was removed")
	}
}

// A pre-created symlink in place of the isolation root is refused.
func TestMakeRunRootRefusesSymlink(t *testing.T) {
	work := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(work, fmt.Sprintf("artex-bridge-%d", os.Getuid()))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := makeRunRoot(work); err == nil {
		t.Fatal("symlinked isolation root accepted")
	}
}

func TestSplitList(t *testing.T) {
	if got := splitList(" a, ,b ,, c "); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("splitList = %q", got)
	}
	if got := splitList(""); got != nil {
		t.Fatalf("splitList(\"\") = %q", got)
	}
}

// Connections beyond the cap wait until an earlier one closes.
func TestLimitListener(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := limitListener(inner, make(chan struct{}, 1))
	defer ln.Close()
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	for range 2 {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	first := <-accepted
	select {
	case <-accepted:
		t.Fatal("second connection accepted beyond the cap")
	case <-time.After(300 * time.Millisecond):
	}
	first.Close()
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("slot not released on Close")
	}
}

// Stale-root sweeping only touches run-<pid>-* entries of dead processes.
func TestRemoveStaleRunRootsIgnoresOthers(t *testing.T) {
	iso := t.TempDir()
	keep := []string{"other", "run-abc-x", "run-0-x", "run--5-x"}
	for _, n := range append(slices.Clone(keep), "run-999998-dead") {
		if err := os.Mkdir(filepath.Join(iso, n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleRunRoots(iso)
	entries, err := os.ReadDir(iso)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(got)
	slices.Sort(keep)
	if !slices.Equal(got, keep) {
		t.Fatalf("left %q, want %q", got, keep)
	}
	removeStaleRunRoots(filepath.Join(iso, "missing")) // must not panic
}

// A regular file squatting on the isolation root path is refused.
func TestMakeRunRootRefusesFile(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, fmt.Sprintf("artex-bridge-%d", os.Getuid())), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := makeRunRoot(work); err == nil {
		t.Fatal("file accepted as isolation root")
	}
}

// An existing isolation root with loose permissions is tightened to 0700.
func TestMakeRunRootTightensMode(t *testing.T) {
	work := t.TempDir()
	iso := filepath.Join(work, fmt.Sprintf("artex-bridge-%d", os.Getuid()))
	if err := os.Mkdir(iso, 0o755); err != nil {
		t.Fatal(err)
	}
	gotIso, run, err := makeRunRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(gotIso)
	if err != nil || st.Mode().Perm() != 0o700 || !strings.HasPrefix(filepath.Base(run), fmt.Sprintf("run-%d-", os.Getpid())) {
		t.Fatalf("mode %v, run %s, err %v", st.Mode().Perm(), run, err)
	}
}

func TestVersionString(t *testing.T) {
	GitTag, GitCommit, GitDirty, BuildTime = " v1.2.3\n", "abc123", ".dirty", "2026-01-01"
	t.Cleanup(func() { GitTag, GitCommit, GitDirty, BuildTime = "", "", "", "" })
	if got := versionString(); !strings.HasPrefix(got, "artex-claude-code-bridge v1.2.3 abc123.dirty, built on 2026-01-01, with go") {
		t.Fatalf("versionString = %q", got)
	}
}

// Every shutdown signal is caught, so none skips killing round groups.
func TestShutdownSignals(t *testing.T) {
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		if !slices.Contains(shutdownSignals, s) {
			t.Errorf("%v not handled", s)
		}
	}
}

func TestMakePrivateDir(t *testing.T) {
	if makePrivateDir("") != nil {
		t.Fatal("empty dir must be a no-op")
	}
	dir := filepath.Join(t.TempDir(), "dbg")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := makePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v err %v", st.Mode().Perm(), err)
	}
	if makePrivateDir(filepath.Join(dir, "a", "b")) != nil {
		t.Fatal("nested create failed")
	}
}
