package command

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/taknya/slotctl/internal/ports"
)

func TestRunPassesEnvAndCwd(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	r := &Runner{Out: &out, Base: []string{"PATH=/usr/bin:/bin"}}
	v := Vars{
		Project: "demo", Slot: 2, Name: "demo-2", Holder: dir,
		Ports: []ports.Port{{Name: "web", Number: 12100}, {Name: "api_db", Number: 12101}},
		Extra: map[string]string{"EXTRA": "x"},
	}
	err := r.Run(`echo "$SLOTCTL_PROJECT $SLOTCTL_SLOT $SLOTCTL_NAME $SLOTCTL_PORT_WEB $SLOTCTL_PORT_API_DB $EXTRA"; pwd -P`, dir, v, 0)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if lines[0] != "demo 2 demo-2 12100 12101 x" {
		t.Fatalf("env: %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], strings.TrimPrefix(dir, "/private")) {
		t.Fatalf("cwd: %q (want %q)", lines[1], dir)
	}
}

func TestRunReportsFailure(t *testing.T) {
	r := &Runner{Out: &bytes.Buffer{}}
	if err := r.Run("exit 3", t.TempDir(), Vars{}, 0); err == nil {
		t.Fatal("失敗するcommandはerrorを返すはず")
	}
}

func TestEnvIncludesPool(t *testing.T) {
	env := Env(nil, Vars{Project: "demo", Pool: "billing", Slot: 1, Name: "demo-billing-1"})
	var pool, name string
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "SLOTCTL_POOL="):
			pool = kv
		case strings.HasPrefix(kv, "SLOTCTL_NAME="):
			name = kv
		}
	}
	if pool != "SLOTCTL_POOL=billing" || name != "SLOTCTL_NAME=demo-billing-1" {
		t.Fatalf("env: %v", env)
	}
}

func TestRunWithTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	r := &Runner{Out: &bytes.Buffer{}, KillGrace: time.Second}
	started := time.Now()
	err := r.Run("sleep 300 & echo $! > "+pidFile+"; wait", t.TempDir(), Vars{}, 500*time.Millisecond)
	var te *TimeoutError
	if !errors.As(err, &te) || !te.Reaped || te.Timeout != 500*time.Millisecond {
		t.Fatalf("err: %v", err)
	}
	if d := time.Since(started); d < 450*time.Millisecond || d > 5*time.Second {
		t.Fatalf("所要: %v", d)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(pid, 0) == nil {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("孫process %d が残っている", pid)
	}
}

// SIGTERMを無視するcommandは、KillGrace後のSIGKILLで止める。
func TestRunWithTimeoutEscalatesToSIGKILL(t *testing.T) {
	r := &Runner{Out: &bytes.Buffer{}, KillGrace: 300 * time.Millisecond}
	started := time.Now()
	err := r.Run(`trap '' TERM; while :; do sleep 0.1; done`, t.TempDir(), Vars{}, 300*time.Millisecond)
	var te *TimeoutError
	if !errors.As(err, &te) || !te.Reaped {
		t.Fatalf("err: %v", err)
	}
	if d := time.Since(started); d < 550*time.Millisecond || d > 5*time.Second {
		t.Fatalf("所要: %v", d)
	}
}

func TestRunWithTimeoutReturnsTheCommandResultWhenInTime(t *testing.T) {
	r := &Runner{Out: &bytes.Buffer{}}
	if err := r.Run("true", t.TempDir(), Vars{}, time.Minute); err != nil {
		t.Fatal(err)
	}
	err := r.Run("exit 3", t.TempDir(), Vars{}, time.Minute)
	var te *TimeoutError
	if err == nil || errors.As(err, &te) {
		t.Fatalf("timeout内の失敗は、そのままの失敗: %v", err)
	}
}
