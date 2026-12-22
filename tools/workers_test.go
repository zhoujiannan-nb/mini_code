package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type fakeWorkers struct{}

func (f *fakeWorkers) List() string                                 { return "list" }
func (f *fakeWorkers) WorkerInfo() string                           { return "info" }
func (f *fakeWorkers) Create(name, summary, copyFrom string) string { return "create" }
func (f *fakeWorkers) Join(workerID string) string                  { return "join " + workerID }
func (f *fakeWorkers) Leave() string                                { return "leave" }
func (f *fakeWorkers) Update(summary string) string                 { return "update" }
func (f *fakeWorkers) History(limit int) string                     { return "history" }
func (f *fakeWorkers) Messages(sessionID string, chars int) string  { return "messages" }

func TestWorkersToolHasNoNoteActions(t *testing.T) {
	tool := NewWorkersTool(&fakeWorkers{})
	buf, err := json.Marshal(tool.Parameters())
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	schema := string(buf)
	for _, want := range []string{"list", "create", "messages"} {
		if !strings.Contains(schema, want) {
			t.Fatalf("schema lost %q:\n%s", want, schema)
		}
	}
	for _, banned := range []string{"note_read", "note_write", `"content"`} {
		if strings.Contains(schema, banned) {
			t.Fatalf("schema still advertises %q:\n%s", banned, schema)
		}
	}
	d := tool.Description()
	if strings.Contains(d, "note_read") || strings.Contains(d, "note_write") || strings.Contains(d, "公约") {
		t.Fatalf("description still mentions notes:\n%s", d)
	}
	for _, action := range []string{"note_read", "note_write"} {
		res, err := tool.Execute(context.Background(), map[string]interface{}{"action": action, "content": "新约定"})
		if err != nil {
			t.Fatalf("Execute(%s): %v", action, err)
		}
		if !strings.Contains(res.Text, "未知 action") {
			t.Fatalf("%s should fall through to the unknown-action hint: %q", action, res.Text)
		}
	}
}
