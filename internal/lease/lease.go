// Package lease は、枠を借りる・延ばす・返す・一覧する規則である。
// 時刻は注入され、commandの実行と記録は呼び出し側が渡した実体で行う。
package lease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"time"

	"github.com/taknya/slotctl/internal/command"
	"github.com/taknya/slotctl/internal/config"
	"github.com/taknya/slotctl/internal/eventlog"
	"github.com/taknya/slotctl/internal/ports"
	"github.com/taknya/slotctl/internal/store"
)

// Runner は、up・downのcommandを走らせる。timeoutが正なら、超えたcommandを止めてerrorを返す。0なら待ち続ける。
type Runner interface {
	Run(command, dir string, v command.Vars, timeout time.Duration) error
}

// downStaleGrace は、downのtimeoutに足す余裕。これを過ぎてもdown中の印が残っていれば、
// downを走らせたprocessが消えた（kill -9・電源断など）とみなし、別のprocessがやり直す。
const downStaleGrace = time.Minute

// Manager は、1つのprojectの1つのholderが枠を扱うための入口である。
type Manager struct {
	Cfg    *config.Config
	Store  *store.Store
	Holder string
	Now    func() time.Time
	Runner Runner
	Events *eventlog.Log
	// Warn は、記録やcommandの失敗など、命令を止めない警告の流し先。
	Warn io.Writer
}

// NoSlotError は、掃除後もpoolに空きが無いことを表す。
type NoSlotError struct {
	Project string
	Pool    string
	Leases  []store.Lease // poolの使用中の枠
}

func (e *NoSlotError) Error() string {
	return fmt.Sprintf("project %q の pool %q に空きがありません", e.Project, e.Pool)
}

// Grant は、acquireの結果である。
type Grant struct {
	store.Lease
	Name     string
	PortBase int // poolのport帯の先頭。portの名前を持たないpoolでは0
	Ports    []ports.Port
	Created  bool // 新しく借りた（同じholderの延長ではない）
}

func (m *Manager) ttlSeconds() int64 { return int64(m.Cfg.TTL / time.Second) }

func (m *Manager) warnf(format string, args ...any) {
	if m.Warn != nil {
		fmt.Fprintf(m.Warn, "slotctl: "+format+"\n", args...)
	}
}

func (m *Manager) record(ev eventlog.Event) {
	if m.Events == nil {
		return
	}
	if err := m.Events.Record(ev); err != nil {
		m.warnf("記録を書けませんでした: %v", err)
	}
}

func (m *Manager) vars(pool string, slot int, holder string, portNames []string, base int) command.Vars {
	return command.Vars{
		Project: m.Cfg.Project,
		Pool:    pool,
		Slot:    slot,
		Name:    m.Cfg.SlotNameIn(pool, slot),
		Holder:  holder,
		Ports:   ports.Assign(portNames, base, slot),
		Extra:   m.Cfg.Env,
	}
}

// poolBand は、portの名前を持つpoolの帯を割り当てる。
func (m *Manager) poolBand(ctx context.Context, tx *sql.Tx, p config.Pool, _ int) (int, error) {
	if len(p.PortNames) == 0 {
		return 0, nil
	}
	return store.EnsurePoolBand(ctx, tx, m.Cfg.Project, p.Name, m.Cfg.PortStart)
}

// DowningError は、そのholderの枠がdown中（または、downが途中で終わったまま）で、延長も再利用もできないことを表す。
type DowningError struct {
	Name  string
	Stale bool // down中の印が古い（downを走らせたprocessが消えたらしい）
}

func (e *DowningError) Error() string {
	if e.Stale {
		return fmt.Sprintf("%s は前回のdownが途中で終わったままです。slotctl release で返してから借り直してください", e.Name)
	}
	return fmt.Sprintf("%s は返却のdown中です。終わってから借り直してください", e.Name)
}

// claim は、downを走らせると決めた1つのleaseである。
type claim struct {
	lease   store.Lease // DownStartedAtは、自分が付けた印
	pool    config.Pool
	base    int
	missing error // poolが設定に無い・操作が未定義で、downを走らせられない
}

// downingActive は、leaseに、いま生きているdown中の印が付いているかを返す。
func (m *Manager) downingActive(l store.Lease, now int64) bool {
	if l.DownStartedAt == 0 {
		return false
	}
	timeout := m.Cfg.DownTimeout
	if p, ok := m.Cfg.Pool(l.Pool); ok {
		timeout = p.DownTimeout
	}
	limit := timeout + downStaleGrace + 2*command.DefaultKillGrace
	return now < l.DownStartedAt+int64(limit/time.Second)
}

// due は、期限切れ（reclaimではreclaim_afterを超えた）leaseを選ぶ。
func (m *Manager) due(leases []store.Lease, trigger string, now int64) []store.Lease {
	var out []store.Lease
	for _, l := range leases {
		if pool, ok := m.Cfg.Pool(l.Pool); ok && pool.NeverReclaim {
			continue
		}
		due := l.ExpiresAt <= now
		if trigger == "reclaim" {
			due = l.RenewedAt+int64(m.Cfg.ReclaimAfter/time.Second) <= now
		}
		if due {
			out = append(out, l)
		}
	}
	return out
}

// claim は、leasesのdownを走らせる権利を取る。transactionの中で、各leaseにdown中の印を付ける。
// 印が生きているleaseは、別のprocessがdownを走らせているのでbusyに分ける。
// 取った後、transactionを閉じてから走らせる（runClaims）。downがかかる間、状態DBのlockを握らないため。
func (m *Manager) claim(ctx context.Context, tx *sql.Tx, leases []store.Lease, now, projectBase int64) (claims []claim, busy []store.Lease, err error) {
	for _, l := range leases {
		if m.downingActive(l, now) {
			busy = append(busy, l)
			continue
		}
		p, ok := m.Cfg.Pool(l.Pool)
		if !ok || !p.OperationsDefined {
			claims = append(claims, claim{lease: l, missing: fmt.Errorf("%s のpool %q が設定に無く、downを実行できません", m.Cfg.SlotNameIn(l.Pool, l.Slot), l.Pool)})
			continue
		}
		base, err := m.poolBand(ctx, tx, p, int(projectBase))
		if err != nil {
			return claims, busy, err
		}
		l.DownStartedAt = now
		if err := store.MarkDowning(ctx, tx, l, now); err != nil {
			return claims, busy, err
		}
		claims = append(claims, claim{lease: l, pool: p, base: base})
	}
	return claims, busy, nil
}

// runClaims は、取った権利ごとに、transactionの外でdownを走らせ、結果をleaseと記録へ反映する。
// 成功ならleaseを消す。失敗（timeoutを含む）なら、leaseは貸出中のまま残し、down中の印だけ消して、次の命令でやり直せるようにする。
// eventは記録する出来事の名前（reclaim・release）、triggerはreclaimのきっかけ。
func (m *Manager) runClaims(ctx context.Context, event, trigger string, claims []claim) []error {
	var failures []error
	for _, c := range claims {
		l := c.lease
		started := time.Now()
		downErr := c.missing
		if downErr != nil {
			m.warnf("%v", downErr)
		} else {
			downErr = m.runDown(c.pool, l.Slot, l.Holder, c.base)
			if err := m.finishDown(ctx, l, downErr); err != nil {
				m.warnf("%s のleaseを更新できませんでした: %v", m.Cfg.SlotNameIn(l.Pool, l.Slot), err)
				if downErr == nil {
					downErr = fmt.Errorf("downは成功しましたが、leaseを消せませんでした: %w", err)
				}
			}
		}
		ev := eventlog.Event{Event: event, Pool: l.Pool, Holder: l.Holder, Slot: l.Slot, Trigger: trigger, OK: eventlog.BoolPtr(downErr == nil), MS: eventlog.MS(time.Since(started))}
		if downErr != nil {
			ev.Error = downErr.Error()
			failures = append(failures, downErr)
		}
		m.record(ev)
	}
	return failures
}

// finishDown は、downの結果をleaseに反映する。
func (m *Manager) finishDown(ctx context.Context, l store.Lease, downErr error) error {
	return m.Store.Tx(ctx, func(tx *sql.Tx) error {
		if downErr == nil {
			return store.DeleteLease(ctx, tx, l)
		}
		return store.ClearDowning(ctx, tx, l)
	})
}

// extendOwn は、同じholderの枠があれば延長してgに入れる。down中の枠は延長せず、DowningErrorを返す。
func (m *Manager) extendOwn(ctx context.Context, tx *sql.Tx, pool config.Pool, now int64, g *Grant) (bool, error) {
	own, err := store.LeaseOfHolder(ctx, tx, m.Cfg.Project, pool.Name, m.Holder)
	if err != nil || own == nil {
		return false, err
	}
	if own.DownStartedAt != 0 {
		return false, &DowningError{Name: m.Cfg.SlotNameIn(own.Pool, own.Slot), Stale: !m.downingActive(*own, now)}
	}
	exp := now + m.ttlSeconds()
	if err := store.ExtendLease(ctx, tx, own.Project, own.Pool, own.Slot, now, exp); err != nil {
		return false, err
	}
	own.RenewedAt, own.ExpiresAt = now, exp
	g.Lease = *own
	return true, nil
}

// place は、poolの最小番号の空き枠を貸す。空きが無ければNoSlotErrorを返す（errorではなく値で）。
func (m *Manager) place(ctx context.Context, tx *sql.Tx, pool config.Pool, now int64, g *Grant) (*NoSlotError, error) {
	leases, err := store.LeasesOfPool(ctx, tx, m.Cfg.Project, pool.Name)
	if err != nil {
		return nil, err
	}
	taken := map[int]bool{}
	for _, l := range leases {
		taken[l.Slot] = true // down中の枠も、leaseが残る間は使用中
	}
	for slot := 1; slot <= pool.Count; slot++ {
		if taken[slot] {
			continue
		}
		exp := now + m.ttlSeconds()
		g.Lease = store.Lease{Project: m.Cfg.Project, Pool: pool.Name, Slot: slot, Holder: m.Holder, AcquiredAt: now, RenewedAt: now, ExpiresAt: exp}
		g.Created = true
		return nil, store.InsertLease(ctx, tx, g.Lease)
	}
	return &NoSlotError{Project: m.Cfg.Project, Pool: pool.Name, Leases: leases}, nil
}

// Acquire は、同じholderなら延長だけ行い、それ以外は全poolの期限切れを空けて最小の空き枠を貸す。
// 期限切れの枠のdownは、状態DBのtransactionの外で走らせる（downがかかる間、他のprocessを待たせない）。
// 走らせる間、そのleaseにはdown中の印が付き、他のprocessは再利用もdownの二重実行もしない。
// 期限切れが無ければ、延長・空き枠の選択・割当を1つのtransactionで行い、別processへの二重割当を防ぐ。
func (m *Manager) Acquire(ctx context.Context, pool config.Pool) (*Grant, error) {
	started := time.Now()
	var g Grant
	var noSlot *NoSlotError
	var claims []claim
	err := m.Store.Tx(ctx, func(tx *sql.Tx) error {
		projectBase, err := store.EnsureProject(ctx, tx, m.Cfg.Project, m.Cfg.PortStart)
		if err != nil {
			return err
		}
		g.PortBase, err = m.poolBand(ctx, tx, pool, projectBase)
		if err != nil {
			return err
		}
		now := m.Now().Unix()
		if done, err := m.extendOwn(ctx, tx, pool, now, &g); err != nil || done {
			return err
		}
		all, err := store.LeasesOf(ctx, tx, m.Cfg.Project)
		if err != nil {
			return err
		}
		// 個々のdown失敗は貸出中のまま保持し、他の空き枠を探す。他のprocessがdown中の枠は、そのままにする。
		if claims, _, err = m.claim(ctx, tx, m.due(all, "acquire", now), now, int64(projectBase)); err != nil || len(claims) > 0 {
			return err
		}
		noSlot, err = m.place(ctx, tx, pool, now, &g)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(claims) > 0 {
		m.runClaims(ctx, "reclaim", "acquire", claims)
		err = m.Store.Tx(ctx, func(tx *sql.Tx) error {
			now := m.Now().Unix()
			if done, err := m.extendOwn(ctx, tx, pool, now, &g); err != nil || done {
				return err
			}
			var err error
			noSlot, err = m.place(ctx, tx, pool, now, &g)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if noSlot != nil {
		m.record(eventlog.Event{Event: "acquire", Pool: pool.Name, Holder: m.Holder, OK: eventlog.BoolPtr(false), MS: eventlog.MS(time.Since(started)), Error: "no free slot"})
		return nil, noSlot
	}
	g.Name = m.Cfg.SlotNameIn(pool.Name, g.Slot)
	g.Ports = ports.Assign(pool.PortNames, g.PortBase, g.Slot)
	if !g.Created {
		return &g, nil
	}
	if err := m.runUp(ctx, pool, &g); err != nil {
		m.record(eventlog.Event{Event: "acquire", Pool: pool.Name, Holder: m.Holder, Slot: g.Slot, OK: eventlog.BoolPtr(false), MS: eventlog.MS(time.Since(started)), Error: err.Error()})
		return nil, fmt.Errorf("up が失敗したので枠を返しました: %w", err)
	}
	m.record(eventlog.Event{Event: "acquire", Pool: pool.Name, Holder: m.Holder, Slot: g.Slot, OK: eventlog.BoolPtr(true), MS: eventlog.MS(time.Since(started))})
	return &g, nil
}

// Reclaim は、最後のハートビートからreclaim_afterたった枠を全poolで空ける。
// downはtransactionの外で走らせ、他のprocessがdown中の枠は、そのprocessに任せる。
func (m *Manager) Reclaim(ctx context.Context) error {
	var claims []claim
	err := m.Store.Tx(ctx, func(tx *sql.Tx) error {
		base, err := store.EnsureProject(ctx, tx, m.Cfg.Project, m.Cfg.PortStart)
		if err != nil {
			return err
		}
		all, err := store.LeasesOf(ctx, tx, m.Cfg.Project)
		if err != nil {
			return err
		}
		claims, _, err = m.claim(ctx, tx, m.due(all, "reclaim", m.Now().Unix()), m.Now().Unix(), int64(base))
		return err
	})
	if err != nil {
		return err
	}
	return errors.Join(m.runClaims(ctx, "reclaim", "reclaim", claims)...)
}

// runUp は、poolのupを走らせて記録する。commandが無ければ何もしない。失敗したらleaseを消す。
func (m *Manager) runUp(ctx context.Context, pool config.Pool, g *Grant) error {
	if pool.Up == "" {
		return nil
	}
	started := time.Now()
	err := m.Runner.Run(pool.Up, m.Holder, m.vars(pool.Name, g.Slot, m.Holder, pool.PortNames, g.PortBase), 0)
	ev := eventlog.Event{Event: "up", Pool: pool.Name, Holder: m.Holder, Slot: g.Slot, OK: eventlog.BoolPtr(err == nil), MS: eventlog.MS(time.Since(started))}
	if err != nil {
		ev.Error = err.Error()
	}
	m.record(ev)
	if err != nil {
		m.dropLease(ctx, g.Lease)
	}
	return err
}

// downDir は、downを走らせるcwdを返す。holderのdirectoryがあればそこ、無ければ（worktreeを消された後など）
// slotctl.tomlを見つけた場所にする。envのSLOTCTL_HOLDERは元のholderのままである。
func (m *Manager) downDir(holder string) string {
	if _, err := os.Stat(holder); errors.Is(err, fs.ErrNotExist) {
		return m.Cfg.Root
	}
	return holder
}

// runDown は、holderのenvでpoolのdownを、pool.DownTimeoutを上限に走らせて記録する。失敗は警告を出して、errorを返す。
// timeoutを超えたdownはprocess groupごと止め、失敗として扱う。
func (m *Manager) runDown(pool config.Pool, slot int, holder string, base int) error {
	if pool.Down == "" {
		return nil
	}
	started := time.Now()
	err := m.Runner.Run(pool.Down, m.downDir(holder), m.vars(pool.Name, slot, holder, pool.PortNames, base), pool.DownTimeout)
	ev := eventlog.Event{Event: "down", Pool: pool.Name, Holder: holder, Slot: slot, OK: eventlog.BoolPtr(err == nil), MS: eventlog.MS(time.Since(started))}
	if err != nil {
		ev.Error = err.Error()
		m.warnf("%s のdownが失敗しました（holder %s）: %v", m.Cfg.SlotNameIn(pool.Name, slot), holder, err)
	}
	m.record(ev)
	return err
}

func (m *Manager) dropLease(ctx context.Context, l store.Lease) {
	err := m.Store.Tx(ctx, func(tx *sql.Tx) error { return store.DeleteLease(ctx, tx, l) })
	if err != nil {
		m.warnf("leaseを消せませんでした: %v", err)
	}
}

// Renew は、holderの全poolのleaseの期限を「今＋ttl」にする。leaseが無ければ何もしない。commandは走らせず、記録も書かない。
func (m *Manager) Renew(ctx context.Context) error {
	now := m.Now().Unix()
	return m.Store.Tx(ctx, func(tx *sql.Tx) error {
		return store.ExtendHolder(ctx, tx, m.Cfg.Project, m.Holder, now, now+m.ttlSeconds())
	})
}

// Release は、指定poolまたはholderの全poolの枠を、down成功後だけ空ける。
// downはtransactionの外で走らせる。別のprocessがdown中の枠は、二重に走らせず失敗として知らせる。
func (m *Manager) Release(ctx context.Context, pool string) error {
	var claims []claim
	var failures []error
	err := m.Store.Tx(ctx, func(tx *sql.Tx) error {
		projectBase, found, err := store.ProjectBase(ctx, tx, m.Cfg.Project)
		if err != nil || !found {
			return err
		}
		all, err := store.LeasesOfHolder(ctx, tx, m.Cfg.Project, m.Holder)
		if err != nil {
			return err
		}
		var leases []store.Lease
		for _, l := range all {
			if pool == "" || pool == l.Pool {
				leases = append(leases, l)
			}
		}
		var busy []store.Lease
		claims, busy, err = m.claim(ctx, tx, leases, m.Now().Unix(), int64(projectBase))
		for _, l := range busy {
			failures = append(failures, &DowningError{Name: m.Cfg.SlotNameIn(l.Pool, l.Slot)})
		}
		return err
	})
	if err != nil {
		return err
	}
	failures = append(failures, m.runClaims(ctx, "release", "", claims)...)
	return errors.Join(failures...)
}

// State は、枠の状態である。
type State string

const (
	Lent State = "lent"
	Free State = "free"
)

// SlotStatus は、1つの枠の状態である。
type SlotStatus struct {
	NeverReclaim      bool
	OperationsDefined bool
	Pool              string
	Slot              int
	Name              string
	State             State
	Holder            string
	ExpiresAt         int64
	Downing           bool // down中。stateはlentのまま
	Ports             []ports.Port
}

// Status は、projectの全poolの全枠の状態を、poolの名前順で返す。
func (m *Manager) Status(ctx context.Context) ([]SlotStatus, error) {
	pools := m.Cfg.Pools()
	bases := make([]int, len(pools))
	var leases []store.Lease
	err := m.Store.Tx(ctx, func(tx *sql.Tx) error {
		projectBase, err := store.EnsureProject(ctx, tx, m.Cfg.Project, m.Cfg.PortStart)
		if err != nil {
			return err
		}
		for i, p := range pools {
			if bases[i], err = m.poolBand(ctx, tx, p, projectBase); err != nil {
				return err
			}
		}
		leases, err = store.LeasesOf(ctx, tx, m.Cfg.Project)
		return err
	})
	if err != nil {
		return nil, err
	}
	type key struct {
		pool string
		slot int
	}
	byKey := map[key]store.Lease{}
	for _, l := range leases {
		byKey[key{l.Pool, l.Slot}] = l
	}
	var out []SlotStatus
	for i, p := range pools {
		for slot := 1; slot <= p.Count; slot++ {
			st := SlotStatus{NeverReclaim: p.NeverReclaim, Pool: p.Name, Slot: slot, Name: m.Cfg.SlotNameIn(p.Name, slot), State: Free, Ports: ports.Assign(p.PortNames, bases[i], slot), OperationsDefined: p.OperationsDefined}
			if l, ok := byKey[key{p.Name, slot}]; ok {
				delete(byKey, key{p.Name, slot})
				st.State = Lent
				st.Holder, st.ExpiresAt, st.Downing = l.Holder, l.ExpiresAt, l.DownStartedAt != 0
			}
			out = append(out, st)
		}
	}
	for _, l := range byKey {
		st := SlotStatus{Pool: l.Pool, Slot: l.Slot, Name: m.Cfg.SlotNameIn(l.Pool, l.Slot), State: Lent, Holder: l.Holder, ExpiresAt: l.ExpiresAt, Downing: l.DownStartedAt != 0}
		for i, p := range pools {
			if p.Name == l.Pool {
				st.OperationsDefined = p.OperationsDefined
				st.NeverReclaim = p.NeverReclaim
				st.Ports = ports.Assign(p.PortNames, bases[i], l.Slot)
				break
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pool != out[j].Pool {
			return out[i].Pool < out[j].Pool
		}
		return out[i].Slot < out[j].Slot
	})
	return out, nil
}
