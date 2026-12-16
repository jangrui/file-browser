// Package bus 实现进程内事件总线：同步 pre-hook（可拒绝操作）+ 异步订阅（panic 隔离）。
//
// core.EventBus / core.Event 是本包类型的别名；vfs、auth 等底层包直接依赖本包发布事件。
package bus

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"filebrowser/internal/core/errs"
)

// 文件事件类型。pre-* 为同步前置钩子，可通过返回错误拒绝操作。
const (
	PreUpload     = "pre-upload"
	Upload        = "upload"
	PreDownload   = "pre-download"
	Download      = "download"
	PreDelete     = "pre-delete"
	Delete        = "delete"
	PreRename     = "pre-rename"
	Rename        = "rename"
	PreMkdir      = "pre-mkdir"
	Mkdir         = "mkdir"
	Copy          = "copy"
	Chown         = "chown"
	FirstUpload   = "first-upload"
	FirstDownload = "first-download"
)

// 账户 / 系统事件类型。
const (
	Login       = "login"
	LoginFailed = "login-failed"
	Logout      = "logout"
	UserCreate  = "user-create"
	UserUpdate  = "user-update"
	UserDelete  = "user-delete"
	GroupCreate = "group-create"
	GroupUpdate = "group-update"
	GroupDelete = "group-delete"
	// ConfigChange 由 admin 修改存储/挂载等配置时发布，Extra["kind"] 说明对象类型。
	ConfigChange = "config-change"
)

// 事件状态。
const (
	StatusOK     = "ok"
	StatusFailed = "failed"
)

// Wildcard 订阅全部事件。
const Wildcard = "*"

// Event 是总线上传递的事件。Pre 钩子可以修改 Extra 向后续处理传递信息。
type Event struct {
	ID          string         `json:"id"`
	Type        string         `json:"type"`
	Time        time.Time      `json:"time"`
	Username    string         `json:"username,omitempty"`
	UserID      uint           `json:"user_id,omitempty"`
	Protocol    string         `json:"protocol,omitempty"`
	IP          string         `json:"ip,omitempty"`
	VirtualPath string         `json:"virtual_path,omitempty"`
	TargetPath  string         `json:"target_path,omitempty"`
	Size        int64          `json:"size"`
	Status      string         `json:"status,omitempty"`
	Error       string         `json:"error,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// PreHook 同步前置钩子：返回非 nil 错误即拒绝操作（建议返回 *errs.Error，否则包装为 rejected）。
type PreHook func(ctx context.Context, ev *Event) error

// Handler 异步订阅处理函数；panic 会被捕获并记录日志，不影响其他订阅者。
type Handler func(ctx context.Context, ev Event)

// Bus 事件总线。零值不可用，请用 New。
type Bus struct {
	mu     sync.RWMutex
	pre    map[string][]hookEntry
	subs   map[string][]*subscriber
	nextID int
	closed bool

	pendMu  sync.Mutex
	pending int
	pendCnd *sync.Cond
}

type hookEntry struct {
	id int
	fn PreHook
}

type subscriber struct {
	id    int
	name  string
	fn    Handler
	ch    chan Event
	done  chan struct{}
	bus   *Bus
	once  sync.Once
	alive bool
}

// QueueSize 每个订阅者的缓冲队列长度；满时退化为独立 goroutine 投递（不阻塞发布方、不丢事件）。
const QueueSize = 4096

// New 创建事件总线。
func New() *Bus {
	b := &Bus{pre: map[string][]hookEntry{}, subs: map[string][]*subscriber{}}
	b.pendCnd = sync.NewCond(&b.pendMu)
	return b
}

// OnPre 注册同步前置钩子，typ 可为具体类型或 "*"。返回取消函数。
func (b *Bus) OnPre(typ string, fn PreHook) (cancel func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	id := b.nextID
	b.pre[typ] = append(b.pre[typ], hookEntry{id: id, fn: fn})
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		hs := b.pre[typ]
		for i, h := range hs {
			if h.id == id {
				b.pre[typ] = append(hs[:i:i], hs[i+1:]...)
				return
			}
		}
	}
}

// Pre 依次执行 typ 对应的前置钩子与通配钩子，任一返回错误即中止并返回该错误。
// 钩子 panic 视为拒绝（安全优先）。
func (b *Bus) Pre(ctx context.Context, ev *Event) (err error) {
	fill(ev)
	b.mu.RLock()
	hooks := append(append([]hookEntry(nil), b.pre[ev.Type]...), b.pre[Wildcard]...)
	b.mu.RUnlock()
	for _, h := range hooks {
		if err = callPre(ctx, h.fn, ev); err != nil {
			if _, ok := err.(*errs.Error); !ok {
				err = errs.Rejected("操作被拒绝：%v", err).Wrap(err)
			}
			return err
		}
	}
	return nil
}

func callPre(ctx context.Context, fn PreHook, ev *Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("事件前置钩子 panic", "type", ev.Type, "panic", r, "stack", string(debug.Stack()))
			err = errs.Internal(fmt.Errorf("pre-hook panic: %v", r))
		}
	}()
	return fn(ctx, ev)
}

// Subscribe 注册异步订阅者，typ 可为具体类型、"*" 或前缀匹配（以 "*" 结尾，如 "pre-*" 不建议）。
// name 用于日志定位。返回取消函数。每个订阅者有独立队列，同一订阅者内按发布顺序处理。
func (b *Bus) Subscribe(name, typ string, fn Handler) (cancel func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	s := &subscriber{id: b.nextID, name: name, fn: fn, ch: make(chan Event, QueueSize), done: make(chan struct{}), bus: b, alive: true}
	go s.loop()
	b.subs[typ] = append(b.subs[typ], s)
	return func() {
		b.mu.Lock()
		ss := b.subs[typ]
		for i, x := range ss {
			if x.id == s.id {
				b.subs[typ] = append(ss[:i:i], ss[i+1:]...)
				break
			}
		}
		b.mu.Unlock()
		s.stop()
	}
}

// Publish 异步投递事件给订阅者，立即返回。
func (b *Bus) Publish(ctx context.Context, ev Event) {
	fill(&ev)
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return
	}
	var targets []*subscriber
	for typ, ss := range b.subs {
		if matches(typ, ev.Type) {
			targets = append(targets, ss...)
		}
	}
	for _, s := range targets {
		b.addPending(1)
		select {
		case s.ch <- ev:
		default:
			slog.Warn("事件订阅者队列已满，改为独立协程投递", "subscriber", s.name, "type", ev.Type)
			go s.handle(ev)
		}
	}
	b.mu.RUnlock()
}

// Flush 等待已发布事件全部处理完毕（主要用于测试与优雅退出）。
func (b *Bus) Flush(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		b.pendMu.Lock()
		for b.pending > 0 {
			b.pendCnd.Wait()
		}
		b.pendMu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 停止接收新事件，等待队列处理完（受 ctx 限制）后停止所有订阅者。
func (b *Bus) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	err := b.Flush(ctx)
	b.mu.Lock()
	for _, ss := range b.subs {
		for _, s := range ss {
			s.stop()
		}
	}
	b.subs = map[string][]*subscriber{}
	b.mu.Unlock()
	return err
}

func (b *Bus) addPending(n int) {
	b.pendMu.Lock()
	b.pending += n
	if b.pending <= 0 {
		b.pending = 0
		b.pendCnd.Broadcast()
	}
	b.pendMu.Unlock()
}

func (s *subscriber) loop() {
	for {
		select {
		case ev := <-s.ch:
			s.handle(ev)
		case <-s.done:
			// 处理剩余事件后退出
			for {
				select {
				case ev := <-s.ch:
					s.handle(ev)
				default:
					return
				}
			}
		}
	}
}

func (s *subscriber) handle(ev Event) {
	defer s.bus.addPending(-1)
	defer func() {
		if r := recover(); r != nil {
			slog.Error("事件订阅者 panic", "subscriber", s.name, "type", ev.Type, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	s.fn(context.Background(), ev)
}

func (s *subscriber) stop() { s.once.Do(func() { close(s.done) }) }

func matches(pattern, typ string) bool {
	if pattern == Wildcard || pattern == typ {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(typ, strings.TrimSuffix(pattern, "*"))
	}
	return false
}

func fill(ev *Event) {
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	if ev.Status == "" {
		ev.Status = StatusOK
	}
}
