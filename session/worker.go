package session

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/user/mini_code/provider"
	"github.com/user/mini_code/tools"
	"github.com/user/mini_code/util"
)

const (
	MaxWorkerNameRunes    = 40
	MaxWorkerSummaryRunes = 400
	MaxWorkers            = 5
)

type WorkerService struct {
	store      *SessionStore
	mgr        *SessionManager
	mu         sync.Mutex
	maxWorkers atomic.Int64
}

func NewWorkerService(store *SessionStore, mgr *SessionManager) *WorkerService {
	w := &WorkerService{store: store, mgr: mgr}
	w.maxWorkers.Store(MaxWorkers)
	return w
}

func (w *WorkerService) SetMaxWorkers(n int) {
	if n < 1 || n > 100 {
		n = MaxWorkers
	}
	w.maxWorkers.Store(int64(n))
}

func (w *WorkerService) maxLimit() int {
	if n := int(w.maxWorkers.Load()); n >= 1 {
		return n
	}
	return MaxWorkers
}

func (w *WorkerService) List() ([]WorkerRecord, error) { return w.store.ListWorkers() }

func (w *WorkerService) Get(workerID string) (*WorkerRecord, error) {
	return w.store.GetWorker(workerID)
}

func (w *WorkerService) Create(name, summary, baseDir, copyFrom string) (*WorkerRecord, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("worker 名称不能为空")
	}
	if len([]rune(name)) > MaxWorkerNameRunes {
		return nil, fmt.Errorf("worker 名称过长(最多 %d 字)", MaxWorkerNameRunes)
	}
	if err := validateWorkerName(name); err != nil {
		return nil, err
	}
	summary = strings.TrimSpace(summary)
	if len([]rune(summary)) > MaxWorkerSummaryRunes {
		return nil, fmt.Errorf("worker 摘要过长(最多 %d 字)", MaxWorkerSummaryRunes)
	}
	if existing, err := w.store.GetWorkerByName(name); err == nil && existing != nil {
		return nil, fmt.Errorf("已经有一个同名 worker:%s(id %s)。要加入它请用 join;要换个名字再来。", name, existing.WorkerID)
	}
	if n, err := w.store.countWorkers(); err != nil {
		return nil, err
	} else if n >= w.maxLimit() {
		return nil, fmt.Errorf("worker 最多 %d 个(固定的「%s」也占一格),先删一个再建", w.maxLimit(), WorkerOtherName)
	}
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("当前会话没有工作目录,无法创建 worker 的共享目录")
	}
	info, err := os.Stat(baseDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("基础目录不存在或不是目录: %s", baseDir)
	}

	dir := uniqueWorkerDir(baseDir, "worker-"+workerSlug(name))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("创建工作目录失败: %w", err)
	}
	if copyFrom != "" {
		if msg, err := seedFrom(dir, copyFrom); err != nil {
			return nil, fmt.Errorf("复制起点目录失败: %w", err)
		} else if msg != "" {
			slog.Info("worker workspace seeded", "dir", dir, "from", msg)
		}
	}
	rec := &WorkerRecord{Name: name, Summary: summary, WorkDir: dir}
	if err := w.store.CreateWorker(rec); err != nil {
		return nil, err
	}
	slog.Info("worker created", "worker", rec.WorkerID, "name", name, "dir", dir)
	return rec, nil
}

func validateWorkerName(name string) error {
	if strings.ContainsAny(name, "/\\:*?\"<>|") {
		return fmt.Errorf("worker 名称不能包含路径分隔符或保留字符:/ \\ : * ? \" < > |")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("worker 名称不能包含换行或控制字符")
		}
	}
	if name == "." || name == ".." {
		return fmt.Errorf("worker 名称不能是 . 或 ..")
	}
	return nil
}

func (w *WorkerService) UpdateSummary(workerID, summary string) error {
	summary = strings.TrimSpace(summary)
	if len([]rune(summary)) > MaxWorkerSummaryRunes {
		return fmt.Errorf("worker 摘要过长(最多 %d 字)", MaxWorkerSummaryRunes)
	}
	rec, err := w.store.GetWorker(workerID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("worker 不存在: %s", workerID)
	}
	rec.Summary = summary
	return w.store.UpdateWorker(rec)
}

func (w *WorkerService) Rename(workerID, newName string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return fmt.Errorf("worker 名称不能为空")
	}
	if len([]rune(newName)) > MaxWorkerNameRunes {
		return fmt.Errorf("worker 名称过长(最多 %d 字)", MaxWorkerNameRunes)
	}
	if err := validateWorkerName(newName); err != nil {
		return err
	}
	rec, err := w.store.GetWorker(workerID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("worker 不存在: %s", workerID)
	}
	if IsReservedWorker(workerID) {
		return fmt.Errorf("「%s」是固定的兜底 worker,名字写死了", rec.Name)
	}
	if rec.Builtin {
		return fmt.Errorf("%s 是内置分桶,不是工作线,不能改名", rec.Name)
	}
	if existing, err := w.store.GetWorkerByName(newName); err == nil && existing != nil && existing.WorkerID != workerID {
		return fmt.Errorf("已经有一个同名 worker:%s(id %s)。换个名字,或者直接加入那个。", newName, existing.WorkerID)
	}
	if rec.Name == newName {
		return nil
	}
	old := rec.Name
	rec.Name = newName
	if err := w.store.UpdateWorker(rec); err != nil {
		return err
	}
	n := 0
	if ids, err := w.store.ListWorkerSessions(workerID); err == nil {
		for _, sid := range ids {
			if sess, err := w.mgr.Get(sid); err == nil && sess != nil {
				sess.setWorkerNameLabel(newName)
				n++
				continue
			}
			if err := w.store.RelabelWorkerSession(sid, workerID, newName); err == nil {
				n++
			}
		}
	}
	slog.Info("worker renamed", "worker", workerID, "from", old, "to", newName, "relabeled", n, "dir", rec.WorkDir)
	return nil
}

func (w *WorkerService) Delete(workerID string) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rec, err := w.store.GetWorker(workerID)
	if err != nil {
		return 0, err
	}
	if rec == nil {
		return 0, fmt.Errorf("worker 不存在: %s", workerID)
	}
	if IsReservedWorker(workerID) {
		return 0, fmt.Errorf("「%s」是固定的兜底 worker,不能删除", rec.Name)
	}
	ids, err := w.store.ListWorkerSessions(workerID)
	if err != nil {
		return 0, err
	}
	for _, sid := range ids {
		if err := w.mgr.Delete(sid); err != nil {
			return len(ids), fmt.Errorf("删除会话 %s 失败: %w", sid, err)
		}
	}
	if err := w.store.DeleteWorker(workerID); err != nil {
		return len(ids), err
	}
	slog.Info("worker deleted", "worker", workerID, "name", rec.Name, "sessions", len(ids), "dir_kept", rec.WorkDir)
	return len(ids), nil
}

func (w *WorkerService) sessionOf(sessionID string) (*Session, error) {
	sess, err := w.mgr.Get(sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("会话不存在: %s", sessionID)
	}
	return sess, nil
}

func (w *WorkerService) Join(sessionID, workerID string) (*WorkerRecord, error) {
	rec, err := w.store.GetWorker(workerID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, fmt.Errorf("worker 不存在: %s", workerID)
	}
	if rec.Builtin {
		return nil, fmt.Errorf("%s 是内置分桶,不能加入", rec.Name)
	}
	sess, err := w.sessionOf(sessionID)
	if err != nil {
		return nil, err
	}
	if err := w.attach(sess, rec); err != nil {
		return nil, err
	}
	slog.Info("session joined worker", "session", sessionID, "worker", rec.WorkerID, "dir", rec.WorkDir)
	return rec, nil
}

func (w *WorkerService) attach(sess *Session, rec *WorkerRecord) error {
	if sess == nil {
		return fmt.Errorf("会话不存在")
	}
	if rec == nil {
		return fmt.Errorf("worker 不存在")
	}
	name, dir := rec.Name, rec.WorkDir
	if rec.Builtin {
		name, dir = "", ""
	}
	sess.SetWorkerMembership(rec.WorkerID, name, dir)
	return nil
}

func (w *WorkerService) Leave(sessionID string) error {
	sess, err := w.sessionOf(sessionID)
	if err != nil {
		return err
	}
	sess.SetWorkerMembership(WorkerOtherID, "", "")
	slog.Info("session left worker", "session", sessionID, "to", WorkerOtherID)
	return nil
}

func (w *WorkerService) Unarchive(sessionID string) error {
	sess, err := w.sessionOf(sessionID)
	if err != nil {
		return err
	}
	sess.mu.Lock()
	from := sess.record.WorkerID
	sess.mu.Unlock()
	if from != WorkerArchivedID && from != WorkerOtherID && from != "" {
		return fmt.Errorf("恢复归档只能把「已归档」里的会话放回「其他」")
	}
	return w.Leave(sessionID)
}

func (w *WorkerService) Move(sessionID, bucket string) error {
	if bucket == WorkerUnassignedID || bucket == WorkerAllID || bucket == WorkerOtherID {
		return w.Unarchive(sessionID)
	}
	if bucket == WorkerArchivedID {
		if err := w.store.ensureArchivedBucket(); err != nil {
			return err
		}
	}
	rec, err := w.store.GetWorker(bucket)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("worker 不存在: %s", bucket)
	}
	sess, err := w.sessionOf(sessionID)
	if err != nil {
		return err
	}
	if err := w.attach(sess, rec); err != nil {
		return err
	}
	slog.Info("session moved", "session", sessionID, "worker", rec.WorkerID, "name", rec.Name)
	return nil
}

func (m *SessionManager) MoveToWorker(sessionID, bucket string) error {
	w := m.Workers()
	if w == nil {
		return fmt.Errorf("worker 服务未启用")
	}
	return w.Move(sessionID, bucket)
}

const (
	workerNoticeJoin = "__MC_WORKER_JOIN__"
	workerNoticeNote = "__MC_WORKER_NOTE__"
	workerNoticeRole = "user"
)

func IsWorkerNotice(m provider.Message) bool {
	if m.Role != workerNoticeRole {
		return false
	}
	t := m.GetText()
	return strings.Contains(t, workerNoticeJoin) || strings.Contains(t, workerNoticeNote)
}

func StripWorkerNotices(messages []provider.Message) []provider.Message {
	out := make([]provider.Message, 0, len(messages))
	for _, m := range messages {
		if IsWorkerNotice(m) {
			continue
		}
		out = append(out, m)
	}
	return out
}

func workerSlug(name string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(name) {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_'
		if ok {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-.")
	if slug == "" {
		return util.RandomHex(4)
	}
	if len(slug) > 24 {
		slug = slug[:24]
	}
	return strings.Trim(slug, "-.")
}

func uniqueWorkerDir(base, name string) string {
	p := filepath.Join(base, name)
	for i := 2; pathExists(p); i++ {
		p = filepath.Join(base, fmt.Sprintf("%s-%d", name, i))
	}
	return p
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func seedFrom(dir, copyFrom string) (string, error) {
	src, err := filepath.Abs(strings.TrimSpace(copyFrom))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("copy_from 不存在: %s", src)
	}
	if src == filepath.Clean(dir) || strings.HasPrefix(strings.ToLower(src+string(os.PathSeparator)), strings.ToLower(dir+string(os.PathSeparator))) {
		return "", fmt.Errorf("copy_from 不能是新工作目录本身或它里面的东西: %s", src)
	}
	if info.IsDir() {
		if err := tools.CopyTree(src, dir); err != nil {
			return "", err
		}
		return src, nil
	}
	return src, tools.CopyTree(src, filepath.Join(dir, filepath.Base(src)))
}
