// Package command は、枠のup・downをenvつきで`sh -c`で走らせる。
package command

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/taknya/slotctl/internal/ports"
)

// Vars は、commandに渡す枠の情報である。
type Vars struct {
	Project string
	Pool    string
	Slot    int
	Name    string
	Holder  string
	Ports   []ports.Port
	// Extra は、machine設定のenv。
	Extra map[string]string
}

// Env は、baseにSLOTCTL_*とmachine設定のenvを足したenvを返す。
func Env(base []string, v Vars) []string {
	env := append([]string{}, base...)
	env = append(env,
		"SLOTCTL_PROJECT="+v.Project,
		"SLOTCTL_POOL="+v.Pool,
		fmt.Sprintf("SLOTCTL_SLOT=%d", v.Slot),
		"SLOTCTL_NAME="+v.Name,
		"SLOTCTL_HOLDER="+v.Holder,
	)
	for _, p := range v.Ports {
		env = append(env, fmt.Sprintf("SLOTCTL_PORT_%s=%d", strings.ToUpper(p.Name), p.Number))
	}
	keys := make([]string, 0, len(v.Extra))
	for k := range v.Extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+v.Extra[k])
	}
	return env
}

// TimeoutError は、commandがtimeoutを超えて打ち切られたことを表す。
type TimeoutError struct {
	Timeout time.Duration
	// Reaped は、打ち切った後にcommandのprocessが終わったことを確かめられたか。
	// falseなら、killしてもprocessが終わらなかった（OSの待ちに入ったままなど）。
	Reaped bool
}

func (e *TimeoutError) Error() string {
	if e.Reaped {
		return fmt.Sprintf("timeout（%v）を超えたので、processをgroupごと止めました", e.Timeout)
	}
	return fmt.Sprintf("timeout（%v）を超え、processをgroupごとkillしても終わりませんでした", e.Timeout)
}

// DefaultKillGrace は、timeout後にSIGTERMからSIGKILLまで、またSIGKILLから諦めるまでの待ち。
const DefaultKillGrace = 3 * time.Second

// Runner は、commandを走らせる。
type Runner struct {
	// Out は、commandのstdoutとstderrの流し先。stdoutを汚さないようstderrを渡す。
	Out io.Writer
	// Base は、commandの元のenv。nilならこのprocessのenv。
	Base []string
	// KillGrace は、timeout後にSIGTERMを送ってからSIGKILLを送るまで（と、SIGKILLの後に終わりを待つ長さ）。0なら既定値。
	KillGrace time.Duration
}

// Run は、dirをcwdにして、commandを`sh -c`で走らせる。
// timeoutが正なら、超えた時点でcommandのprocess groupごと止めて*TimeoutErrorを返す（SIGTERM、KillGrace後にSIGKILL）。
// 0なら待ち続ける。timeoutがある間は、孫processまで止められるよう、commandを新しいprocess groupで走らせる。
func (r *Runner) Run(command, dir string, v Vars, timeout time.Duration) error {
	base := r.Base
	if base == nil {
		base = os.Environ()
	}
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = Env(base, v)
	cmd.Stdout = r.Out
	cmd.Stderr = r.Out
	if timeout <= 0 {
		return cmd.Run()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
	}
	grace := r.KillGrace
	if grace <= 0 {
		grace = DefaultKillGrace
	}
	pgid := cmd.Process.Pid
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-done:
		_ = syscall.Kill(-pgid, syscall.SIGKILL) // shだけが終わって孫が残る場合に備える
		return &TimeoutError{Timeout: timeout, Reaped: true}
	case <-time.After(grace):
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	select {
	case <-done:
		return &TimeoutError{Timeout: timeout, Reaped: true}
	case <-time.After(grace):
		// killしても終わらない（OSの待ちに入ったprocess）。slotctlまで固まらないよう、待つのをやめる。
		return &TimeoutError{Timeout: timeout}
	}
}
