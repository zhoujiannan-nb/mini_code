package session

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func isDirPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func looseDirNameKey(name string) string {
	s := strings.ToLower(name)
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return s
}

// recoverExistingDirPath returns an existing directory that is equivalent to
// want when want itself is gone. Each missing path segment is matched against
// the existing sibling directories while ignoring '-' and '_' differences, so
// a renamed/deleted root (for example D:\mini_code-work -> D:\mini-code-work)
// heals to the directory that still exists instead of being recreated under
// the old spelling.
func recoverExistingDirPath(want string) string {
	want = filepath.Clean(strings.TrimSpace(want))
	if want == "" || want == "." {
		return ""
	}
	if isDirPath(want) {
		return want
	}
	if !filepath.IsAbs(want) {
		return ""
	}
	vol := filepath.VolumeName(want)
	rest := strings.TrimPrefix(want, vol)
	rest = strings.TrimLeft(rest, `/\`)
	if rest == "" {
		return ""
	}
	current := vol + string(os.PathSeparator)
	for _, seg := range strings.Split(rest, string(os.PathSeparator)) {
		if seg == "" || seg == "." {
			continue
		}
		candidate := filepath.Join(current, seg)
		if isDirPath(candidate) {
			current = candidate
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return ""
		}
		key := looseDirNameKey(seg)
		match := ""
		matches := 0
		for _, entry := range entries {
			if !entry.IsDir() || looseDirNameKey(entry.Name()) != key {
				continue
			}
			match = entry.Name()
			matches++
		}
		if matches != 1 {
			return ""
		}
		current = filepath.Join(current, match)
	}
	if !isDirPath(current) {
		return ""
	}
	return current
}

// migrateWorkDirs repairs persisted session/worker work directories whose path
// no longer exists because the folder was renamed or moved. It keeps the
// database consistent on startup so no task or tool later recreates the stale
// directory.
func (s *SessionStore) migrateWorkDirs() {
	if rows, err := s.db.FetchAll(`SELECT worker_id, work_dir FROM workers WHERE COALESCE(work_dir, '') <> ''`); err == nil {
		for _, row := range rows {
			id := asString(row["worker_id"])
			wd := asString(row["work_dir"])
			if isDirPath(wd) {
				continue
			}
			fixed := recoverExistingDirPath(wd)
			if fixed == "" || fixed == wd {
				continue
			}
			if _, err := s.db.Execute("UPDATE workers SET work_dir = ?, updated_at = ? WHERE worker_id = ?",
				fixed, time.Now().Format(time.RFC3339), id); err != nil {
				slog.Warn("repair worker workspace failed", "worker", id, "err", err)
				continue
			}
			slog.Info("repaired missing worker workspace path", "worker", id, "from", wd, "to", fixed)
		}
	}

	rows, err := s.db.FetchAll(`SELECT session_id, work_dir, metadata FROM sessions WHERE COALESCE(work_dir, '') <> '' OR COALESCE(metadata, '') LIKE '%worker_dir%'`)
	if err != nil {
		return
	}
	for _, row := range rows {
		id := asString(row["session_id"])
		wd := asString(row["work_dir"])
		metaRaw := asString(row["metadata"])
		newWD := wd
		if wd != "" && !isDirPath(wd) {
			if fixed := recoverExistingDirPath(wd); fixed != "" && fixed != wd {
				newWD = fixed
			}
		}
		newMeta := metaRaw
		if metaRaw != "" {
			var meta map[string]interface{}
			if json.Unmarshal([]byte(metaRaw), &meta) == nil {
				if v, ok := meta[workerDirMetaKey].(string); ok && v != "" && !isDirPath(v) {
					if fixed := recoverExistingDirPath(v); fixed != "" && fixed != v {
						meta[workerDirMetaKey] = fixed
						if b, err := json.Marshal(meta); err == nil {
							newMeta = string(b)
						}
					}
				}
			}
		}
		if newWD == wd && newMeta == metaRaw {
			continue
		}
		if _, err := s.db.Execute("UPDATE sessions SET work_dir = ?, metadata = ? WHERE session_id = ?",
			newWD, newMeta, id); err != nil {
			slog.Warn("repair session workspace failed", "session", id, "err", err)
			continue
		}
		slog.Info("repaired missing session workspace path", "session", id, "from", wd, "to", newWD)
	}
}
