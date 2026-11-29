package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hangingDown は、起動したら印のfileを作り、gateのfileができるまで終わらないdownを返す。
// 固まったsimctl shutdownの代わりである。
type hangingDown struct {
	started string // downが始まった印
	gate    string // これを作ると全てのdownが終わる
	log     string // downを始めるたびに1行足す
	script  string
}

func newHangingDown(t *testing.T) *hangingDown {
	t.Helper()
	dir := t.TempDir()
	h := &hangingDown{started: filepath.Join(dir, "started"), gate: filepath.Join(dir, "gate"), log: filepath.Join(dir, "log")}
	h.script = fmt.Sprintf(`echo run >> %[1]s; : > %[2]s; while [ ! -e %[3]s ]; do sleep 0.05; done`, h.log, h.started, h.gate)
	t.Cleanup(h.open) // 失敗してもbackgroundのdownを残さない
	return h
}

func (h *hangingDown) open() {
	if f, err := os.Create(h.gate); err == nil {
		f.Close()
	}
}

func (h *hangingDown) waitStarted(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(h.started); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("downが始まらない")
}

func (h *hangingDown) runs(t *testing.T) int { return len(readLines(t, h.log)) }

// within は、fnがd以内に終わらなければ失敗にする。固まる側を待たずに、他のprocessの動きを確かめるため。
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s が %v 以内に終わらない（状態DBのlockを握られている）", what, d)
	}
}

// startBackground は、命令を別goroutineで走らせ、終わったら終了codeを返すchannelを返す。
func startBackground(e *testEnv, cwd string, args ...string) chan int {
	ch := make(chan int, 1)
	go func() {
		code, _, _ := e.run(cwd, args...)
		ch <- code
	}()
	return ch
}

func waitCode(t *testing.T, ch chan int, what string) int {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(20 * time.Second):
		t.Fatalf("%s が終わらない", what)
		return -1
	}
}

// downの最中でも、他のprocessがstatus・acquire・renewで状態DBを使える。
func TestHangingDownDoesNotHoldTheStateLock(t *testing.T) {
	for _, cmd := range []string{"release", "reclaim"} {
		t.Run(cmd, func(t *testing.T) {
			e := newTestEnv(t)
			h := newHangingDown(t)
			root := e.project(fmt.Sprintf("project='demo'\n[pools.dev]\ndown=%q\n", h.script), map[string]int{"dev": 2})
			a, b := holderDir(t, root, "a"), holderDir(t, root, "b")
			mustAcquire(t, e, a)

			cwd := a
			if cmd == "reclaim" {
				e.advance(31 * time.Minute) // reclaim_after（30m）を超える
				cwd = b
			}
			bg := startBackground(e, cwd, cmd)
			h.waitStarted(t)

			within(t, 5*time.Second, "status", func() {
				if code, _, errs := e.run(b, "status", "--json"); code != 0 {
					t.Errorf("status: %d %s", code, errs)
				}
			})
			within(t, 5*time.Second, "renew", func() {
				if code, _, errs := e.run(b, "renew"); code != 0 {
					t.Errorf("renew: %d %s", code, errs)
				}
			})
			// 別のholderは、downの最中の枠を避けて空きの枠を借りられる。
			within(t, 5*time.Second, "acquire", func() {
				if code, _, errs := e.run(b, "acquire", "dev", "--json"); code != 0 {
					t.Errorf("acquire: %d %s", code, errs)
				}
			})

			h.open()
			if code := waitCode(t, bg, cmd); code != 0 {
				t.Fatalf("%s: %d", cmd, code)
			}
		})
	}
}

// down中の枠は、他のprocessが再利用も、downの二重実行もしない。
func TestDowningSlotIsNotReusedNorDownedTwice(t *testing.T) {
	e := newTestEnv(t)
	h := newHangingDown(t)
	// 時計を31分進めても、down中の印が古い（downを走らせたprocessが消えた）とはみなされない長さにする。
	root := e.project(fmt.Sprintf("project='demo'\n[lease]\ndown_timeout='1h'\n[pools.dev]\ndown=%q\n", h.script), map[string]int{"dev": 1})
	a, b := holderDir(t, root, "a"), holderDir(t, root, "b")
	mustAcquire(t, e, a)
	bg := startBackground(e, a, "release")
	h.waitStarted(t)

	within(t, 5*time.Second, "acquire・reclaim", func() {
		e.advance(31 * time.Minute) // 期限もreclaim_afterも超える。それでもdown中の枠には触れない
		if code, _, errs := e.run(b, "acquire", "dev"); code != 3 {
			t.Errorf("down中の1枠しか無いpoolへのacquire: %d（want 3）%s", code, errs)
		}
		if code, _, errs := e.run(b, "reclaim"); code != 0 {
			t.Errorf("reclaim: %d %s", code, errs)
		}
		// 同じholderが、返却中の枠を「延長済み」として受け取らない。
		if code, _, _ := e.run(a, "acquire", "dev"); code == 0 {
			t.Error("返却中の自分の枠のacquireが成功した")
		}
		// 同じholderの二重のreleaseも、downを重ねて走らせない。
		if code, _, _ := e.run(a, "release"); code != 1 {
			t.Errorf("down中のrelease: %d（want 1）", code)
		}
	})
	if n := h.runs(t); n != 1 {
		t.Fatalf("downが %d 回走った（want 1）", n)
	}
	s := findSlot(t, statusPools(t, e, b), "dev", 1)
	if s.State != "lent" || s.Holder != a {
		t.Fatalf("down中の枠: %+v", s)
	}

	h.open()
	if code := waitCode(t, bg, "release"); code != 0 {
		t.Fatalf("release: %d", code)
	}
	if s := findSlot(t, statusPools(t, e, b), "dev", 1); s.State != "free" {
		t.Fatalf("downが終わったら空く: %+v", s)
	}
	if code, _, errs := e.run(b, "acquire", "dev"); code != 0 {
		t.Fatalf("空いた後のacquire: %d %s", code, errs)
	}
}

// downが固まったまま、そのprocessが消えた（kill -9など）ときは、timeoutと余裕を過ぎれば別のprocessがdownをやり直せる。
func TestStaleDowningMarkIsRetried(t *testing.T) {
	e := newTestEnv(t)
	h := newHangingDown(t)
	root := e.project(fmt.Sprintf("project='demo'\n[lease]\ndown_timeout='1m'\n[pools.dev]\ndown=%q\n", h.script), map[string]int{"dev": 1})
	a := holderDir(t, root, "a")
	mustAcquire(t, e, a)
	first := startBackground(e, a, "release")
	h.waitStarted(t)

	e.advance(10 * time.Minute) // down_timeout（1m）と余裕を十分に超える
	second := startBackground(e, a, "release")
	deadline := time.Now().Add(10 * time.Second)
	for h.runs(t) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := h.runs(t); n != 2 {
		t.Fatalf("古いdown中の印は、やり直す（downの回数 %d、want 2）", n)
	}
	h.open()
	waitCode(t, first, "1つ目のrelease")
	waitCode(t, second, "2つ目のrelease")
	if s := findSlot(t, statusPools(t, e, a), "dev", 1); s.State != "free" {
		t.Fatalf("%+v", s)
	}
}

// downのtimeout。process groupごと止め、失敗として扱い、leaseは残す。
func TestDownTimeoutKillsProcessGroupAndKeepsLease(t *testing.T) {
	for _, cmd := range []string{"release", "reclaim", "acquire"} {
		t.Run(cmd, func(t *testing.T) {
			e := newTestEnv(t)
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pid")
			// sleepを孫processにして、groupごと止められるかを確かめる。
			down := fmt.Sprintf("sleep 300 & echo $! > %s; wait", pidFile)
			root := e.project(fmt.Sprintf("project='demo'\n[lease]\ndown_timeout='1s'\n[pools.dev]\ndown=%q\n", down), map[string]int{"dev": 1})
			a, b := holderDir(t, root, "a"), holderDir(t, root, "b")
			mustAcquire(t, e, a)

			cwd, args, want := a, []string{"release"}, 1
			switch cmd {
			case "reclaim":
				e.advance(31 * time.Minute)
				cwd, args = b, []string{"reclaim"}
			case "acquire":
				e.advance(11 * time.Minute) // ttl切れ
				cwd, args, want = b, []string{"acquire", "dev"}, 3
			}
			started := time.Now()
			var code int
			var errs string
			within(t, 15*time.Second, cmd, func() { code, _, errs = e.run(cwd, args...) })
			if code != want {
				t.Fatalf("%s: %d（want %d）%s", cmd, code, want, errs)
			}
			if d := time.Since(started); d < 900*time.Millisecond {
				t.Fatalf("timeoutより前に終わった: %v", d)
			}
			if !strings.Contains(errs, "timeout") {
				t.Fatalf("stderrにtimeoutが無い: %q", errs)
			}
			pid := readPID(t, pidFile)
			time.Sleep(200 * time.Millisecond)
			if err := syscall.Kill(pid, 0); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("孫process %d が残っている", pid)
			}
			// leaseは残り、down中の印は消えている（次の命令でやり直せる）。
			s := findSlot(t, statusPools(t, e, a), "dev", 1)
			if s.State != "lent" || s.Holder != a || s.Downing {
				t.Fatalf("timeout後の枠: %+v", s)
			}
			var downFailed bool
			for _, ev := range rawEvents(t, e.home) {
				if ev["event"] == "down" && ev["ok"] == false && strings.Contains(fmt.Sprint(ev["error"]), "timeout") {
					downFailed = true
				}
			}
			if !downFailed {
				t.Fatalf("downのtimeoutが記録に無い: %+v", rawEvents(t, e.home))
			}
		})
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	lines := readLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("pid file: %v", lines)
	}
	var pid int
	if _, err := fmt.Sscanf(lines[0], "%d", &pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// timeoutを指定しなくても既定値（5分）で動き、poolごとに上書きできる。
func TestDownTimeoutConfigIsValidated(t *testing.T) {
	for source, wantCode := range map[string]int{
		"project='demo'\n[lease]\ndown_timeout='0s'\n[pools.dev]\n":                     1,
		"project='demo'\n[lease]\ndown_timeout='abc'\n[pools.dev]\n":                    1,
		"project='demo'\n[pools.dev]\ndown_timeout='500ms'\n":                           1,
		"project='demo'\n[lease]\ndown_timeout='2m'\n[pools.dev]\ndown_timeout='30s'\n": 0,
		"project='demo'\n[pools.dev]\n":                                                 0,
	} {
		e := newTestEnv(t)
		root := e.project(source)
		if code, _, errs := e.run(root, "status"); code != wantCode {
			t.Errorf("%q: %d（want %d）%s", source, code, wantCode, errs)
		}
	}
}
