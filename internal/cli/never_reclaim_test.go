package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNeverReclaim(t *testing.T) {
	for _, trigger := range []string{"acquire", "reclaim"} {
		t.Run(trigger, func(t *testing.T) {
			e := newTestEnv(t)
			root := e.project("project='demo'\n[lease]\nttl='1s'\nreclaim_after='2s'\n[pools.acceptance]\nreclaim_after='never'\ndown='true'\n[pools.dev]\ndown='true'\n")
			a, b := holderDir(t, root, "a"), holderDir(t, root, "b")
			acquirePool(t, e, a, "acceptance")
			acquirePool(t, e, a, "dev")
			e.advance(3 * time.Second)
			if trigger == "acquire" {
				code, _, err := e.run(b, "acquire", "acceptance")
				if code != 3 || !strings.Contains(err, a) {
					t.Fatalf("full: %d %s", code, err)
				}
			} else if code, _, err := e.run(b, "reclaim"); code != 0 {
				t.Fatalf("reclaim: %d %s", code, err)
			}
			slots := statusPools(t, e, a)
			if s := findSlot(t, slots, "acceptance", 1); s.State != "lent" || s.Holder != a || !s.NeverReclaim {
				t.Fatalf("acceptance: %+v", s)
			}
			if s := findSlot(t, slots, "dev", 1); s.State != "free" {
				t.Fatalf("dev: %+v", s)
			}
			if code, out, _ := e.run(a, "status"); code != 0 || !strings.Contains(out, "never") {
				t.Fatalf("status: %d %s", code, out)
			}
			acquirePool(t, e, a, "acceptance")
			e.advance(3 * time.Second)
			if code, _, err := e.run(a, "renew"); code != 0 {
				t.Fatalf("renew: %d %s", code, err)
			}
			if s := findSlot(t, statusPools(t, e, a), "acceptance", 1); s.ExpiresAt != e.clock().Add(time.Second).Format(time.RFC3339) {
				t.Fatalf("renew: %+v", s)
			}
			if code, _, err := e.run(a, "release", "acceptance"); code != 0 {
				t.Fatalf("release: %d %s", code, err)
			}
			if s := findSlot(t, statusPools(t, e, b), "acceptance", 1); s.State != "free" {
				t.Fatalf("release: %+v", s)
			}
			acquirePool(t, e, b, "acceptance")
		})
	}
}

func TestPoolReclaimAfterValidation(t *testing.T) {
	for _, value := range []string{"'30m'", "''", "'NEVER'", "1"} {
		t.Run(value, func(t *testing.T) {
			e := newTestEnv(t)
			root := e.project("project='demo'\n[pools.dev]\nreclaim_after=" + value + "\n")
			if code, _, _ := e.run(root, "status"); code != 1 {
				t.Fatalf("code=%d", code)
			}
		})
	}
	e := newTestEnv(t)
	root := e.project("project='demo'\n[pools.dev]\nunknown='never'\n")
	if code, _, _ := e.run(root, "status"); code != 1 {
		t.Fatalf("unknown code=%d", code)
	}
	writeFile(t, filepath.Join(root, "slotctl.toml"), "project='demo'\n[pools.dev]\n")
	if code, _, err := e.run(root, "status"); code != 0 {
		t.Fatalf("omitted: %d %s", code, err)
	}
}
