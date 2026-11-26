package handlers

import (
	"context"
	"errors"
	"fmt"
	"github.com/Sakura520222/Sakura-Bot/internal/contracts"
	"github.com/Sakura520222/Sakura-Bot/internal/engine"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// AIPool bounds both executing and queued requests. Update dispatch stays serial.
type AIPool struct {
	cleanup                             context.Context
	cleanupCancel                       context.CancelFunc
	mu                                  sync.Mutex
	ctx                                 context.Context
	cancel                              context.CancelFunc
	jobs                                chan *AIJob
	slots                               chan struct{}
	active                              map[string]*AIJob
	userSlots                           map[poolAccount]int
	timeout                             time.Duration
	wg                                  sync.WaitGroup
	closed                              bool
	MaxMessages, InboxCapacity, PerUser int
}
type poolAccount struct {
	user              int64
	tenant, community string
}

func accountFor(ctx context.Context, user int64) poolAccount {
	if tc, ok := tenant.FromContext(ctx); ok && (tc.TenantID != tenant.DefaultTenantID || (tc.CommunityID != "" && tc.CommunityID != tenant.DefaultCommunityID)) {
		return poolAccount{user: user, tenant: tc.TenantID, community: tc.CommunityID}
	}
	return poolAccount{user: user}
}
func (a poolAccount) key(scope string) string {
	if a.tenant != "" {
		scope = a.tenant + "/" + a.community + "/" + scope
	}
	return fmt.Sprintf("%d:%s", a.user, scope)
}

type AIJob struct {
	predecessor  *AIJob
	pool         *AIPool
	account      poolAccount
	admitMu      sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	run          func(context.Context)
	key          string
	ID           string
	sealed       atomic.Bool
	inbox        []engine.TurnInput
	inputs       []engine.TurnInput
	reservations []string
	done         chan struct{}
	previous     <-chan struct{}
	releaseOnce  sync.Once
}

func NewAIPool(ctx context.Context, workers, capacity int, timeout time.Duration) *AIPool {
	// Enforce config.AIPoolConfig's documented resource limits at the allocation
	// boundary too. This bounds the sum to 1056, even for direct callers.
	if workers < 1 || workers > 32 || capacity < 1 || capacity > 1024 || timeout <= 0 {
		panic("invalid AI pool configuration")
	}
	// Use an explicit wide type for allocation arithmetic on all Go targets.
	totalCapacity := int64(workers) + int64(capacity)
	ctx, cancel := context.WithCancel(ctx)
	p := &AIPool{ctx: ctx, cancel: cancel, jobs: make(chan *AIJob, totalCapacity), slots: make(chan struct{}, totalCapacity), active: make(map[string]*AIJob), userSlots: make(map[poolAccount]int), timeout: timeout, MaxMessages: 8, InboxCapacity: 8, PerUser: 4}
	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go p.worker()
	}
	return p
}

// Acquire reserves capacity before billing. Release or Submit must follow.
func (p *AIPool) Acquire(user int64) (*AIJob, error) {
	j, existing, err := p.AcquireScoped(user, "private")
	if existing {
		return nil, errors.New("当前问题仍在处理中")
	}
	return j, err
}
func (p *AIPool) AcquireScoped(user int64, scope string) (*AIJob, bool, error) {
	return p.AcquireInContext(context.Background(), user, scope)
}
func (p *AIPool) AcquireInContext(ctx context.Context, user int64, scope string) (*AIJob, bool, error) {
	account := accountFor(ctx, user)
	p.mu.Lock()
	defer p.mu.Unlock()
	key := account.key(scope)
	if p.closed || p.ctx.Err() != nil {
		return nil, false, errors.New("助手正在关闭，请稍后重试。")
	}
	old := p.active[key]
	if old != nil && !old.sealed.Load() && old.ctx.Err() == nil {
		return old, true, nil
	}
	if p.userSlots[account] >= p.PerUser {
		return nil, false, errors.New("你的并发回合已达上限，请稍候。")
	}
	select {
	case p.slots <- struct{}{}:
	default:
		return nil, false, errors.New("助手繁忙，本条消息未扣费，请稍后重试。")
	}
	jobCtx, cancel := context.WithTimeout(p.ctx, p.timeout)
	j := &AIJob{pool: p, account: account, key: key, ID: fmt.Sprintf("%d-%d", user, time.Now().UnixNano()), ctx: jobCtx, cancel: cancel, done: make(chan struct{})}
	if old != nil {
		j.previous = old.done
		j.predecessor = old
	}
	p.active[key] = j
	p.userSlots[account]++
	return j, false, nil
}
func (j *AIJob) Admit(input engine.TurnInput, id string, reserve func() contracts.QuotaCheckResult) (contracts.QuotaCheckResult, bool) {
	p := j.pool
	j.admitMu.Lock()
	defer j.admitMu.Unlock()
	if j.sealed.Load() || j.ctx.Err() != nil {
		return contracts.QuotaCheckResult{Message: "回合已结束，请重新发送。"}, false
	}
	if len(j.inputs) >= p.MaxMessages || len(j.inbox) >= p.InboxCapacity {
		return contracts.QuotaCheckResult{Message: "本回合追问已达上限，本条消息未扣费。"}, false
	}
	q := reserve()
	if !q.Allowed {
		return q, false
	}
	if len(j.inputs) > 0 {
		j.inbox = append(j.inbox, input)
	}
	j.inputs = append(j.inputs, input)
	j.reservations = append(j.reservations, id)
	return q, true
}
func (j *AIJob) Take(final bool) []engine.TurnInput {
	j.admitMu.Lock()
	defer j.admitMu.Unlock()
	out := j.inbox
	j.inbox = nil
	if len(out) == 0 && final {
		j.sealed.Store(true)
	}
	return out
}
func (j *AIJob) Inputs() []engine.TurnInput {
	j.admitMu.Lock()
	defer j.admitMu.Unlock()
	return append([]engine.TurnInput(nil), j.inputs...)
}
func (j *AIJob) ReservationIDs() []string {
	j.admitMu.Lock()
	defer j.admitMu.Unlock()
	j.sealed.Store(true)
	return append([]string(nil), j.reservations...)
}
func (j *AIJob) Release() {
	j.releaseOnce.Do(func() {
		j.cancel()
		j.admitMu.Lock()
		j.sealed.Store(true)
		j.admitMu.Unlock()
		p := j.pool
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.active[j.key] == j {
			delete(p.active, j.key)
			for predecessor := j.predecessor; predecessor != nil; predecessor = predecessor.predecessor {
				select {
				case <-predecessor.done:
					continue
				default:
					p.active[j.key] = predecessor
				}
				break
			}
		}
		p.userSlots[j.account]--
		if p.userSlots[j.account] == 0 {
			delete(p.userSlots, j.account)
		}
		<-p.slots
		close(j.done)
	})
}
func (j *AIJob) Submit(run func(context.Context)) {
	j.run = run
	p := j.pool
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		defer j.Release()
		run(j.ctx)
		return
	}
	p.jobs <- j // Capacity was reserved by Acquire.
	p.mu.Unlock()
}
func (p *AIPool) worker() {
	defer p.wg.Done()
	for j := range p.jobs {
		func() {
			defer j.Release()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("AI worker panic", "panic", r)
				}
			}()
			if j.previous != nil {
				select {
				case <-j.previous:
				case <-j.ctx.Done():
				}
			}
			j.run(j.ctx)
		}()
	}
}
func (p *AIPool) Cancel(user int64) { p.CancelScope(user, "private") }
func (p *AIPool) CancelScope(user int64, scope string) {
	p.CancelInContext(context.Background(), user, scope)
}
func (p *AIPool) CancelInContext(ctx context.Context, user int64, scope string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j := p.active[accountFor(ctx, user).key(scope)]; j != nil {
		for current := j; current != nil; current = current.predecessor {
			current.sealed.Store(true)
			current.cancel()
		}
	}
}
func (p *AIPool) Active(user int64) bool { return p.ActiveScope(user, "private") }
func (p *AIPool) ActiveScope(user int64, scope string) bool {
	return p.ActiveInContext(context.Background(), user, scope)
}
func (p *AIPool) ActiveInContext(ctx context.Context, user int64, scope string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active[accountFor(ctx, user).key(scope)] != nil
}
func (p *AIPool) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.cleanup, p.cleanupCancel = context.WithTimeout(context.Background(), 5*time.Second)
		p.cancel()
		close(p.jobs)
	}
	p.mu.Unlock()
	p.wg.Wait()
	if p.cleanupCancel != nil {
		p.cleanupCancel()
	}
}

func (j *AIJob) Sealed() bool { return j.sealed.Load() }

func (j *AIJob) CleanupContext() context.Context {
	j.pool.mu.Lock()
	defer j.pool.mu.Unlock()
	if j.pool.cleanup != nil {
		return j.pool.cleanup
	}
	return context.Background()
}
