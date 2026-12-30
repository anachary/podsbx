package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestPrune(t *testing.T) {
	d := t.TempDir()
	t.Setenv("PODSBX_HOME", d)
	bin := filepath.Join(d, "podman")
	// A container's state is its name up to the dash. "gone" has no container.
	os.WriteFile(bin, []byte(`#!/bin/sh
for n; do :; done
s=${n%%-*}
case "$1 $2" in
"container exists") [ "$s" != gone ] ;;
"container inspect") [ "$s" != gone ] && echo "$s" ;;
esac
`), 0o755)
	t.Setenv("PODSBX_PODMAN", bin)
	old := time.Now().Add(-time.Hour)
	updateSandboxes(func(m map[string]Sandbox) error {
		for n, sb := range map[string]Sandbox{
			"exited-a": {Created: old}, "running-a": {Created: old}, "exited-kept": {Created: old, Keep: true},
			"gone-old": {Created: old}, "gone-new": {Created: time.Now()}, "created-a": {Created: time.Now()},
		} {
			m[n] = sb
		}
		return nil
	})
	prune()
	sbs, _ := loadSandboxes()
	var got []string
	for n := range sbs {
		got = append(got, n)
	}
	slices.Sort(got)
	if want := []string{"created-a", "exited-kept", "gone-new", "running-a"}; !slices.Equal(got, want) {
		t.Errorf("left %v, want %v", got, want)
	}
}
