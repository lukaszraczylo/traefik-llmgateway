package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func scriptedRead(steps ...string) (func() ([]byte, error), *int) {
	calls := new(int)
	return func() ([]byte, error) {
		s := steps[min(*calls, len(steps)-1)]
		*calls++
		return []byte(s), nil
	}, calls
}

func TestReadStable(t *testing.T) {
	t.Run("returns content only after two identical reads", func(t *testing.T) {
		read, calls := scriptedRead("par", "partial", "full", "full")
		raw, err := readStable(context.Background(), read, time.Millisecond)
		if err != nil || string(raw) != "full" || *calls != 4 {
			t.Fatalf("readStable = %q, %v after %d reads", raw, err, *calls)
		}
	})
	t.Run("gives up on content that keeps changing", func(t *testing.T) {
		n := 0
		_, err := readStable(context.Background(), func() ([]byte, error) {
			n++
			return []byte(strconv.Itoa(n)), nil
		}, time.Millisecond)
		if !errors.Is(err, errUnstableConfig) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("returns a read error", func(t *testing.T) {
		_, err := readStable(context.Background(), func() ([]byte, error) { return nil, os.ErrNotExist }, time.Millisecond)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestReloaderPollNeedsTwoIdenticalReads(t *testing.T) {
	path := writeFile(t, "config.yaml", "v1")
	builds := []string{}
	build := func(raw []byte) (http.Handler, error) {
		builds = append(builds, string(raw))
		return okHandler(), nil
	}
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(okHandler(), func() {}))
	r := newReloader(path, []byte("v1"), build, sw, time.Minute, newLogger("error"))
	ctx := context.Background()
	step := func(content string, want int) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		r.check(ctx, false)
		if len(builds) != want {
			t.Fatalf("after %q: builds = %q, want %d", content, builds, want)
		}
	}
	step("v2 part", 0)
	step("v2 partial", 0)
	step("v2 complete", 0)
	step("v2 complete", 1)
	step("v2 complete", 1)

	// A file that vanishes between two polls restarts the count.
	step("v3", 1)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.check(ctx, false)
	step("v3", 1)
	step("v3", 2)
	if builds[1] != "v3" {
		t.Fatalf("builds = %q", builds)
	}
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
