package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/user/mini_code/tools"
)

const (
	teamMaxTasks       = 256
	teamMaxSafeInteger = int64(9007199254740991)
	teamMaxSubjectLen  = 200
	teamMaxDescription = 16384
)

// TeamTaskView is the durable host-side view of one shared task.
type TeamTaskView struct {
	ID                 string   `json:"id"`
	Revision           int      `json:"revision"`
	Subject            string   `json:"subject"`
	Description        string   `json:"description"`
	Status             string   `json:"status"`
	BlockedBy          []string `json:"blockedBy"`
	WriteScopes        []string `json:"writeScopes"`
	OwnerID            string   `json:"ownerId,omitempty"`
	OwnerName          string   `json:"ownerName,omitempty"`
	Ready              bool     `json:"ready"`
	WriteScopeWarnings []string `json:"writeScopeWarnings"`
}

// TeamProjectionView is the durable client view of one Team state.
type TeamProjectionView struct {
	Enabled bool           `json:"enabled"`
	Tasks   []TeamTaskView `json:"tasks"`
	Failure string         `json:"failure,omitempty"`
}

type teamTaskSnapshot struct {
	ID          string   `json:"id"`
	Revision    int      `json:"revision"`
	Subject     string   `json:"subject"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	OwnerID     string   `json:"ownerId,omitempty"`
	OwnerName   string   `json:"ownerName,omitempty"`
	BlockedBy   []string `json:"blockedBy"`
	WriteScopes []string `json:"writeScopes"`
}

type teamTaskEventPayload struct {
	Version int              `json:"version"`
	TeamID  string           `json:"teamId"`
	Task    teamTaskSnapshot `json:"task"`
}

type teamProjectionState struct {
	rootID         string
	enabled        bool
	enabledSet     bool
	tasks          []teamTaskSnapshot
	nextTaskNumber int64
	failure        string
	hasFailure     bool
}

func emptyTeamState(rootID string) *teamProjectionState {
	return &teamProjectionState{
		rootID:         rootID,
		tasks:          []teamTaskSnapshot{},
		nextTaskNumber: 1,
	}
}

// TeamService owns the persistent shared task board of each root Session.
// It implements tools.TeamTaskBoard for the model-facing Team tools.
type TeamService struct {
	mgr *SessionManager
	mu  sync.Mutex
}

func NewTeamService(mgr *SessionManager) *TeamService {
	return &TeamService{mgr: mgr}
}

type teamSessionMeta struct {
	ID        string
	ParentID  string
	AgentRole string
	Name      string
}

func (s *TeamService) sessionMeta(sessionID string) (*teamSessionMeta, bool) {
	if sessionID == "" {
		return nil, false
	}
	row, err := s.mgr.GetStore().db.FetchOne(
		"SELECT session_id, parent_id, agent_role, metadata FROM sessions WHERE session_id = ?", sessionID)
	if err != nil || row == nil {
		return nil, false
	}
	meta := &teamSessionMeta{
		ID:        asString(row["session_id"]),
		ParentID:  asString(row["parent_id"]),
		AgentRole: asString(row["agent_role"]),
	}
	if raw, ok := row["metadata"].(string); ok && raw != "" {
		m := map[string]interface{}{}
		if json.Unmarshal([]byte(raw), &m) == nil {
			meta.Name = metadataString(&SessionRecord{Metadata: m}, "agent_name")
		}
	}
	return meta, true
}

func (s *TeamService) childMetas(parentID string) []teamSessionMeta {
	rows, err := s.mgr.GetStore().db.FetchAll(
		"SELECT session_id, parent_id, agent_role, metadata FROM sessions WHERE parent_id = ? ORDER BY created_at ASC, session_id ASC", parentID)
	if err != nil {
		return nil
	}
	out := make([]teamSessionMeta, 0, len(rows))
	for _, row := range rows {
		meta := teamSessionMeta{
			ID:        asString(row["session_id"]),
			ParentID:  asString(row["parent_id"]),
			AgentRole: asString(row["agent_role"]),
		}
		if raw, ok := row["metadata"].(string); ok && raw != "" {
			m := map[string]interface{}{}
			if json.Unmarshal([]byte(raw), &m) == nil {
				meta.Name = metadataString(&SessionRecord{Metadata: m}, "agent_name")
			}
		}
		out = append(out, meta)
	}
	return out
}

// rootOf walks the live session tree from callerID to its root Session.
func (s *TeamService) rootOf(callerID string) (string, error) {
	cur := callerID
	seen := map[string]bool{}
	for cur != "" {
		if seen[cur] {
			return "", fmt.Errorf("session parent cycle at %s", cur)
		}
		seen[cur] = true
		meta, ok := s.sessionMeta(cur)
		if !ok {
			return "", fmt.Errorf("session not found: %s", cur)
		}
		if meta.ParentID == "" {
			return cur, nil
		}
		cur = meta.ParentID
	}
	return "", fmt.Errorf("session not found: %s", callerID)
}

// descendants returns every descendant below rootID in breadcrumb order.
func (s *TeamService) descendants(rootID string) []teamSessionMeta {
	out := make([]teamSessionMeta, 0, 8)
	queue := []string{rootID}
	seen := map[string]bool{rootID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range s.childMetas(cur) {
			if child.ID == "" || seen[child.ID] {
				continue
			}
			seen[child.ID] = true
			out = append(out, child)
			queue = append(queue, child.ID)
		}
	}
	return out
}

func (s *TeamService) isDescendantOf(targetID, rootID string) bool {
	if targetID == rootID {
		return true
	}
	cur := targetID
	seen := map[string]bool{}
	for cur != "" && cur != rootID {
		if seen[cur] {
			return false
		}
		seen[cur] = true
		meta, ok := s.sessionMeta(cur)
		if !ok {
			return false
		}
		if meta.ParentID == "" {
			return false
		}
		cur = meta.ParentID
	}
	return cur == rootID
}

func (s *TeamService) memberName(sessionID, rootID string) string {
	if sessionID == rootID {
		return tools.RootAgentName
	}
	if meta, ok := s.sessionMeta(sessionID); ok && meta.Name != "" {
		return meta.Name
	}
	return sessionID
}

// Event replay / projection --------------------------------------------------

const (
	teamModeInvalidMsg = "persisted Agent Teams team/mode payload is invalid"
	teamTaskInvalidMsg = "persisted Agent Teams team/task payload is invalid"
)

var teamTaskIDNumericRe = regexp.MustCompile(`^task-([0-9]+)$`)

func teamValidTaskID(id string) bool {
	m := teamTaskIDNumericRe.FindStringSubmatch(id)
	if m == nil {
		return true
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return false
	}
	return n <= uint64(teamMaxSafeInteger)
}

func teamTaskNumber(id string) (int64, bool) {
	m := teamTaskIDNumericRe.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil || n > uint64(teamMaxSafeInteger) {
		return 0, false
	}
	return int64(n), true
}

func teamJSONNonNegSafeInt(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n != n || n < 0 || n > float64(teamMaxSafeInteger) || n != float64(int64(n)) {
			return 0, false
		}
		return int64(n), true
	case float32:
		return teamJSONNonNegSafeInt(float64(n))
	case int:
		if n < 0 || int64(n) > teamMaxSafeInteger {
			return 0, false
		}
		return int64(n), true
	case int64:
		if n < 0 || n > teamMaxSafeInteger {
			return 0, false
		}
		return n, true
	case json.Number:
		iv, err := n.Int64()
		if err != nil || iv < 0 || iv > teamMaxSafeInteger {
			return 0, false
		}
		return iv, true
	}
	return 0, false
}

func parseTeamModePayload(payload map[string]interface{}) (bool, bool) {
	if len(payload) != 1 {
		return false, false
	}
	raw, ok := payload["enabled"]
	if !ok {
		return false, false
	}
	v, ok := raw.(bool)
	return v, ok
}

func parseTeamSelector(payload map[string]interface{}) (version int64, teamID string, ok bool) {
	versionRaw, hasVersion := payload["version"]
	teamRaw, hasTeam := payload["teamId"]
	if !hasVersion || !hasTeam {
		return 0, "", false
	}
	version, ok = teamJSONNonNegSafeInt(versionRaw)
	if !ok {
		return 0, "", false
	}
	teamID, ok = teamRaw.(string)
	if !ok || teamID == "" {
		return 0, "", false
	}
	return version, teamID, true
}

func parseTeamTaskSnapshot(v interface{}) (teamTaskSnapshot, bool) {
	var out teamTaskSnapshot
	m, ok := v.(map[string]interface{})
	if !ok {
		return out, false
	}
	for k := range m {
		switch k {
		case "id", "revision", "subject", "description", "status", "ownerId", "ownerName", "blockedBy", "writeScopes":
		default:
			return out, false
		}
	}
	idRaw, ok := m["id"]
	if !ok {
		return out, false
	}
	id, ok := idRaw.(string)
	if !ok || id == "" || !teamValidTaskID(id) {
		return out, false
	}
	revRaw, ok := m["revision"]
	if !ok {
		return out, false
	}
	rev, ok := teamJSONNonNegSafeInt(revRaw)
	if !ok || rev < 1 {
		return out, false
	}
	subjectRaw, ok := m["subject"]
	if !ok {
		return out, false
	}
	subject, ok := subjectRaw.(string)
	if !ok {
		return out, false
	}
	descRaw, ok := m["description"]
	if !ok {
		return out, false
	}
	desc, ok := descRaw.(string)
	if !ok {
		return out, false
	}
	statusRaw, ok := m["status"]
	if !ok {
		return out, false
	}
	status, ok := statusRaw.(string)
	if !ok {
		return out, false
	}
	switch status {
	case "pending", "in_progress", "completed", "deleted":
	default:
		return out, false
	}
	ownerID := ""
	if raw, exists := m["ownerId"]; exists {
		s, ok := raw.(string)
		if !ok || s == "" {
			return out, false
		}
		ownerID = s
	}
	ownerName := ""
	if raw, exists := m["ownerName"]; exists {
		s, ok := raw.(string)
		if !ok || s == "" || ownerID == "" {
			return out, false
		}
		ownerName = s
	}
	blockedRaw, ok := m["blockedBy"]
	if !ok {
		return out, false
	}
	blockedArr, ok := blockedRaw.([]interface{})
	if !ok {
		return out, false
	}
	blockedBy := make([]string, 0, len(blockedArr))
	for _, item := range blockedArr {
		s, ok := item.(string)
		if !ok || s == "" || !teamValidTaskID(s) {
			return out, false
		}
		blockedBy = append(blockedBy, s)
	}
	scopesRaw, ok := m["writeScopes"]
	if !ok {
		return out, false
	}
	scopesArr, ok := scopesRaw.([]interface{})
	if !ok {
		return out, false
	}
	writeScopes := make([]string, 0, len(scopesArr))
	for _, item := range scopesArr {
		s, ok := item.(string)
		if !ok {
			return out, false
		}
		writeScopes = append(writeScopes, s)
	}
	out = teamTaskSnapshot{
		ID:          id,
		Revision:    int(rev),
		Subject:     subject,
		Description: desc,
		Status:      status,
		OwnerID:     ownerID,
		OwnerName:   ownerName,
		BlockedBy:   blockedBy,
		WriteScopes: writeScopes,
	}
	return out, true
}

func parseTeamTaskEventPayload(payload map[string]interface{}) (teamTaskSnapshot, bool) {
	var zero teamTaskSnapshot
	if len(payload) != 3 {
		return zero, false
	}
	versionRaw, hasVersion := payload["version"]
	teamRaw, hasTeam := payload["teamId"]
	taskRaw, hasTask := payload["task"]
	if !hasVersion || !hasTeam || !hasTask {
		return zero, false
	}
	version, ok := teamJSONNonNegSafeInt(versionRaw)
	if !ok || version != 2 {
		return zero, false
	}
	teamID, ok := teamRaw.(string)
	if !ok || teamID == "" {
		return zero, false
	}
	_ = teamID
	return parseTeamTaskSnapshot(taskRaw)
}

func (st *teamProjectionState) setFailure(msg string) {
	if !st.hasFailure {
		st.failure = msg
		st.hasFailure = true
	}
}

func (st *teamProjectionState) applyEvent(ev EventRecord) {
	switch ev.Type {
	case EventTeamMode:
		enabled, ok := parseTeamModePayload(ev.Payload)
		if !ok {
			st.setFailure(teamModeInvalidMsg)
			return
		}
		st.enabled = enabled
		st.enabledSet = true
	case EventTeamTask:
		if st.hasFailure {
			return
		}
		version, teamID, ok := parseTeamSelector(ev.Payload)
		if !ok {
			st.setFailure(teamTaskInvalidMsg)
			return
		}
		if teamID != st.rootID {
			return
		}
		if version != 2 {
			st.setFailure("unsupported Agent Teams event version " + strconv.FormatInt(version, 10))
			return
		}
		task, ok := parseTeamTaskEventPayload(ev.Payload)
		if !ok {
			st.setFailure(teamTaskInvalidMsg)
			return
		}
		if err := st.applyTask(task); err != nil {
			st.setFailure(err.Error())
			return
		}
	}
}

func (st *teamProjectionState) applyTask(task teamTaskSnapshot) error {
	index := -1
	var prior *teamTaskSnapshot
	for i := range st.tasks {
		if st.tasks[i].ID == task.ID {
			index = i
			prior = &st.tasks[i]
			break
		}
	}
	if prior == nil && task.Revision != 1 {
		return fmt.Errorf("team task %s must begin at revision 1", teamJSQuote(task.ID))
	}
	if prior != nil && task.Revision != prior.Revision+1 {
		return fmt.Errorf("team task %s revision is not contiguous", teamJSQuote(task.ID))
	}
	if err := assertTeamGraphCandidate(st.tasks, task); err != nil {
		return err
	}
	nextTaskNumber := st.nextTaskNumber
	if number, ok := teamTaskNumber(task.ID); ok {
		if number == teamMaxSafeInteger {
			if number > nextTaskNumber {
				nextTaskNumber = number
			}
		} else if number+1 > nextTaskNumber {
			nextTaskNumber = number + 1
		}
	}
	if !st.enabledSet {
		enabled := true
		st.enabled = enabled
		st.enabledSet = true
	}
	if index < 0 {
		st.tasks = append(st.tasks, task)
	} else {
		st.tasks[index] = task
	}
	st.nextTaskNumber = nextTaskNumber
	return nil
}

func (st *teamProjectionState) findTask(id string) int {
	for i := range st.tasks {
		if st.tasks[i].ID == id {
			return i
		}
	}
	return -1
}

func (st *teamProjectionState) activeTaskCount() int {
	n := 0
	for i := range st.tasks {
		if st.tasks[i].Status != "deleted" {
			n++
		}
	}
	return n
}

func (st *teamProjectionState) boardState() error {
	if st.hasFailure {
		return tools.NewTeamError(tools.TeamErrStateCorrupt, st.failure)
	}
	if !st.enabledSet || !st.enabled {
		return tools.NewTeamError(tools.TeamErrDisabled, "enable Agent Teams for this Session before using the task board")
	}
	return nil
}

func (s *TeamService) loadProjection(rootID string) (*teamProjectionState, error) {
	events, err := s.mgr.GetStore().ListTeamEvents(rootID)
	if err != nil {
		return nil, err
	}
	st := emptyTeamState(rootID)
	for _, ev := range events {
		st.applyEvent(ev)
	}
	return st, nil
}

// Views / task graph ---------------------------------------------------------

func teamScopesOverlap(left, right string) bool {
	return left == right || strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")
}

func teamTaskReady(tasks []teamTaskSnapshot, task teamTaskSnapshot) bool {
	for _, blockerID := range task.BlockedBy {
		found := false
		for i := range tasks {
			if tasks[i].ID == blockerID {
				found = tasks[i].Status == "completed"
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func projectTeamTaskView(tasks []teamTaskSnapshot, task teamTaskSnapshot) tools.TeamTaskToolView {
	warnings := make([]string, 0)
	seen := map[string]bool{}
	if task.Status == "pending" || task.Status == "in_progress" {
		for i := range tasks {
			other := tasks[i]
			if other.ID == task.ID || other.Status != "in_progress" {
				continue
			}
			overlap := false
			for _, left := range task.WriteScopes {
				for _, right := range other.WriteScopes {
					if teamScopesOverlap(left, right) {
						overlap = true
						break
					}
				}
				if overlap {
					break
				}
			}
			if overlap {
				msg := "write scopes overlap with " + other.ID
				if !seen[msg] {
					seen[msg] = true
					warnings = append(warnings, msg)
				}
			}
		}
	}
	owner := task.OwnerName
	if owner == "" {
		owner = task.OwnerID
	}
	view := tools.TeamTaskToolView{
		ID:                 task.ID,
		Revision:           task.Revision,
		Subject:            task.Subject,
		Description:        task.Description,
		Status:             task.Status,
		Owner:              owner,
		OwnerID:            task.OwnerID,
		BlockedBy:          append([]string{}, task.BlockedBy...),
		WriteScopes:        append([]string{}, task.WriteScopes...),
		Ready:              task.Status == "pending" && teamTaskReady(tasks, task),
		WriteScopeWarnings: warnings,
	}
	return view
}

func projectTeamTaskHostView(tasks []teamTaskSnapshot, task teamTaskSnapshot) TeamTaskView {
	tv := projectTeamTaskView(tasks, task)
	return TeamTaskView{
		ID:                 tv.ID,
		Revision:           tv.Revision,
		Subject:            tv.Subject,
		Description:        tv.Description,
		Status:             tv.Status,
		BlockedBy:          append([]string{}, tv.BlockedBy...),
		WriteScopes:        append([]string{}, tv.WriteScopes...),
		OwnerID:            task.OwnerID,
		OwnerName:          task.OwnerName,
		Ready:              tv.Ready,
		WriteScopeWarnings: append([]string{}, tv.WriteScopeWarnings...),
	}
}

type teamGraphViolation string

const (
	teamGraphMissing   teamGraphViolation = "missing"
	teamGraphDuplicate teamGraphViolation = "duplicate"
	teamGraphCycle     teamGraphViolation = "cycle"
)

type teamGraphError struct {
	Message   string
	Violation teamGraphViolation
}

func (e *teamGraphError) Error() string { return e.Message }

func findTeamTaskIn(tasks []teamTaskSnapshot, id string) (teamTaskSnapshot, bool) {
	for i := range tasks {
		if tasks[i].ID == id {
			return tasks[i], true
		}
	}
	return teamTaskSnapshot{}, false
}

func assertTeamGraphCandidate(current []teamTaskSnapshot, candidate teamTaskSnapshot) error {
	combined := make([]teamTaskSnapshot, 0, len(current)+1)
	replaced := false
	for _, task := range current {
		if task.ID == candidate.ID {
			combined = append(combined, candidate)
			replaced = true
		} else {
			combined = append(combined, task)
		}
	}
	if !replaced {
		combined = append(combined, candidate)
	}
	for _, task := range combined {
		if task.Status == "deleted" {
			continue
		}
		seen := map[string]bool{}
		for _, blockerID := range task.BlockedBy {
			if blockerID == task.ID {
				return &teamGraphError{
					Message:   fmt.Sprintf("team task %s cannot block itself", teamJSQuote(task.ID)),
					Violation: teamGraphCycle,
				}
			}
			if seen[blockerID] {
				return &teamGraphError{
					Message:   fmt.Sprintf("team task %s repeats blocker %s", teamJSQuote(task.ID), teamJSQuote(blockerID)),
					Violation: teamGraphDuplicate,
				}
			}
			blocker, found := findTeamTaskIn(combined, blockerID)
			if !found || blocker.Status == "deleted" {
				return &teamGraphError{
					Message:   fmt.Sprintf("blocker task %s for %s is missing or deleted", teamJSQuote(blockerID), teamJSQuote(task.ID)),
					Violation: teamGraphMissing,
				}
			}
			seen[blockerID] = true
		}
	}
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var visit func(id string) error
	visit = func(id string) error {
		if visiting[id] {
			return &teamGraphError{
				Message:   fmt.Sprintf("task dependency cycle includes %s", teamJSQuote(id)),
				Violation: teamGraphCycle,
			}
		}
		if visited[id] {
			return nil
		}
		task, found := findTeamTaskIn(combined, id)
		if !found || task.Status == "deleted" {
			return nil
		}
		visiting[id] = true
		for _, blockerID := range task.BlockedBy {
			if err := visit(blockerID); err != nil {
				return err
			}
		}
		delete(visiting, id)
		visited[id] = true
		return nil
	}
	for _, task := range combined {
		if err := visit(task.ID); err != nil {
			return err
		}
	}
	return nil
}

func mapTeamGraphError(err error) *tools.TeamError {
	var ge *teamGraphError
	if errors.As(err, &ge) {
		code := tools.TeamErrTaskDependencyCycle
		switch ge.Violation {
		case teamGraphMissing:
			code = tools.TeamErrTaskNotFound
		case teamGraphDuplicate:
			code = tools.TeamErrInvalidArgument
		case teamGraphCycle:
			code = tools.TeamErrTaskDependencyCycle
		}
		return tools.NewTeamError(code, ge.Message)
	}
	return tools.NewTeamError(tools.TeamErrInvalidArgument, err.Error())
}

// Validation -----------------------------------------------------------------

func teamUTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func teamRequiredText(value, field string, maxLen int) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", tools.NewTeamError(tools.TeamErrInvalidArgument, field+" must be non-empty")
	}
	if teamUTF16Len(text) > maxLen {
		return "", tools.NewTeamError(tools.TeamErrInvalidArgument, fmt.Sprintf("%s exceeds %d characters", field, maxLen))
	}
	return text, nil
}

var teamDriveRe = regexp.MustCompile(`(?i)^[a-z]:`)

func teamWriteScope(value string) (string, error) {
	normalized := strings.ReplaceAll(value, "\\", "/")
	normalized = strings.TrimPrefix(normalized, "./")
	normalized = strings.TrimRight(normalized, "/")
	invalid := normalized == "" || strings.HasPrefix(normalized, "/") || teamDriveRe.MatchString(normalized)
	if !invalid {
		for _, seg := range strings.Split(normalized, "/") {
			if seg == "" || seg == "." || seg == ".." {
				invalid = true
				break
			}
		}
	}
	if invalid {
		return "", tools.NewTeamError(tools.TeamErrInvalidWriteScope,
			"invalid workspace-relative write scope "+teamJSQuote(value))
	}
	return normalized, nil
}

func teamNormalizeWriteScopes(values []string) ([]string, error) {
	result := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		norm, err := teamWriteScope(value)
		if err != nil {
			return nil, err
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		result = append(result, norm)
	}
	return result, nil
}

func teamJSQuote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return strconv.Quote(s)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Public service API ---------------------------------------------------------

// TeamEnabled reports whether Team mode is selected for the caller's tree.
func (s *TeamService) TeamEnabled(callerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return false
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return false
	}
	return st.enabledSet && st.enabled
}

// TeamSetEnabled saves the root Session's Team selection.
func (s *TeamService) TeamSetEnabled(callerID string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return tools.NewTeamError(tools.TeamErrLeadRequired, "session not found: "+callerID)
	}
	if callerID != rootID {
		return tools.NewTeamError(tools.TeamErrLeadRequired, "change Team mode from the root Session")
	}
	if meta, ok := s.sessionMeta(rootID); ok && meta.AgentRole == "super" {
		return tools.NewTeamError(tools.TeamErrDisabled, "Team mode is not available for this session")
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return err
	}
	current := st.enabledSet && st.enabled
	if current == enabled {
		return nil
	}
	if _, err := s.mgr.GetStore().AppendEvent(rootID, EventTeamMode, 0, map[string]any{"enabled": enabled}); err != nil {
		return err
	}
	return nil
}

// TeamProjection returns the durable client view for the Team rooted at or
// above sessionID.
func (s *TeamService) TeamProjection(sessionID string) (TeamProjectionView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := TeamProjectionView{Tasks: []TeamTaskView{}}
	rootID, err := s.rootOf(sessionID)
	if err != nil {
		return view, err
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return view, err
	}
	view.Enabled = st.enabledSet && st.enabled
	if st.hasFailure {
		view.Failure = st.failure
	}
	for _, task := range st.tasks {
		if task.Status == "deleted" {
			continue
		}
		view.Tasks = append(view.Tasks, projectTeamTaskHostView(st.tasks, task))
	}
	return view, nil
}

// TeamResolveMember resolves an agent name or Session id within the caller's
// Team tree, mirroring the subagent roster naming rules.
func (s *TeamService) TeamResolveMember(callerID, ref string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return "", err
	}
	if ref == "" {
		return "", nil
	}
	if ref == tools.RootAgentName || ref == rootID {
		return rootID, nil
	}
	for _, desc := range s.descendants(rootID) {
		name := desc.Name
		if name == "" {
			name = desc.ID
		}
		if name == ref || desc.ID == ref {
			return desc.ID, nil
		}
	}
	if strings.Contains(ref, "/") {
		return "", tools.NewTeamError(tools.TeamErrMemberNotFound, "agent "+teamJSQuote(ref)+" not found")
	}
	// A single token that names no known member may still be a Session id.
	return ref, nil
}

func (s *TeamService) teamDependencies(values []string, st *teamProjectionState, self string) ([]string, error) {
	result := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, id := range values {
		if self != "" && id == self {
			return nil, tools.NewTeamError(tools.TeamErrTaskDependencyCycle, "a team task cannot block itself")
		}
		if seen[id] {
			return nil, tools.NewTeamError(tools.TeamErrInvalidArgument, "duplicate blocker "+teamJSQuote(id))
		}
		idx := st.findTask(id)
		if idx < 0 || st.tasks[idx].Status == "deleted" {
			return nil, tools.NewTeamError(tools.TeamErrTaskNotFound, "blocker task "+teamJSQuote(id)+" not found")
		}
		seen[id] = true
		result = append(result, id)
	}
	return result, nil
}

func (s *TeamService) appendTeamTask(rootID string, task teamTaskSnapshot) error {
	if task.BlockedBy == nil {
		task.BlockedBy = []string{}
	}
	if task.WriteScopes == nil {
		task.WriteScopes = []string{}
	}
	payload := teamTaskEventPayload{Version: 2, TeamID: rootID, Task: task}
	if _, err := s.mgr.GetStore().AppendEvent(rootID, EventTeamTask, 0, payload); err != nil {
		return tools.NewTeamError(tools.TeamErrTaskPersistenceUnconf,
			fmt.Sprintf("task %s revision %d could not be persisted; read the task before retrying",
				teamJSQuote(task.ID), task.Revision))
	}
	return nil
}

func teamWithoutOwner(task teamTaskSnapshot) teamTaskSnapshot {
	task.OwnerID = ""
	task.OwnerName = ""
	return task
}

// TeamCreateTask implements tools.TeamTaskBoard.
func (s *TeamService) TeamCreateTask(callerID string, req tools.TeamCreateTaskRequest) (tools.TeamTaskToolView, error) {
	var zero tools.TeamTaskToolView
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return zero, err
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return zero, err
	}
	if err := st.boardState(); err != nil {
		return zero, err
	}
	if st.activeTaskCount() >= teamMaxTasks {
		return zero, tools.NewTeamError(tools.TeamErrTaskLimit, fmt.Sprintf("Team task limit %d reached", teamMaxTasks))
	}
	id := fmt.Sprintf("task-%d", st.nextTaskNumber)
	if st.findTask(id) >= 0 {
		return zero, tools.NewTeamError(tools.TeamErrTaskLimit, "Team task id space exhausted")
	}
	subject, err := teamRequiredText(req.Subject, "subject", teamMaxSubjectLen)
	if err != nil {
		return zero, err
	}
	description, err := teamRequiredText(req.Description, "description", teamMaxDescription)
	if err != nil {
		return zero, err
	}
	blockedBy, err := s.teamDependencies(req.BlockedBy, st, "")
	if err != nil {
		return zero, err
	}
	writeScopes, err := teamNormalizeWriteScopes(req.WriteScopes)
	if err != nil {
		return zero, err
	}
	task := teamTaskSnapshot{
		ID:          id,
		Revision:    1,
		Subject:     subject,
		Description: description,
		Status:      "pending",
		BlockedBy:   blockedBy,
		WriteScopes: writeScopes,
	}
	if err := assertTeamGraphCandidate(st.tasks, task); err != nil {
		return zero, mapTeamGraphError(err)
	}
	if err := s.appendTeamTask(rootID, task); err != nil {
		return zero, err
	}
	return projectTeamTaskView(st.tasks, task), nil
}

// TeamListTasks implements tools.TeamTaskBoard.
func (s *TeamService) TeamListTasks(callerID string) ([]tools.TeamTaskToolView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return nil, err
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return nil, err
	}
	if err := st.boardState(); err != nil {
		return nil, err
	}
	out := make([]tools.TeamTaskToolView, 0, len(st.tasks))
	for _, task := range st.tasks {
		if task.Status == "deleted" {
			continue
		}
		out = append(out, projectTeamTaskView(st.tasks, task))
	}
	return out, nil
}

// TeamGetTask implements tools.TeamTaskBoard.
func (s *TeamService) TeamGetTask(callerID, taskID string) (tools.TeamTaskToolView, error) {
	var zero tools.TeamTaskToolView
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return zero, err
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return zero, err
	}
	if err := st.boardState(); err != nil {
		return zero, err
	}
	idx := st.findTask(taskID)
	if idx < 0 {
		return zero, tools.NewTeamError(tools.TeamErrTaskNotFound, "team task "+teamJSQuote(taskID)+" not found")
	}
	return projectTeamTaskView(st.tasks, st.tasks[idx]), nil
}

// TeamUpdateTask implements tools.TeamTaskBoard.
func (s *TeamService) TeamUpdateTask(callerID string, req tools.TeamUpdateTaskRequest) (tools.TeamTaskToolView, error) {
	var zero tools.TeamTaskToolView
	s.mu.Lock()
	defer s.mu.Unlock()
	rootID, err := s.rootOf(callerID)
	if err != nil {
		return zero, err
	}
	st, err := s.loadProjection(rootID)
	if err != nil {
		return zero, err
	}
	if err := st.boardState(); err != nil {
		return zero, err
	}
	idx := st.findTask(req.TaskID)
	if idx < 0 {
		return zero, tools.NewTeamError(tools.TeamErrTaskNotFound, "team task "+teamJSQuote(req.TaskID)+" not found")
	}
	current := st.tasks[idx]
	if current.Revision != req.ExpectedRevision {
		return zero, tools.NewTeamError(tools.TeamErrTaskStaleRevision,
			fmt.Sprintf("stale team task %s revision %d; current revision is %d",
				teamJSQuote(current.ID), req.ExpectedRevision, current.Revision))
	}
	if current.Status == "deleted" {
		return zero, tools.NewTeamError(tools.TeamErrTaskDeleted, "team task "+teamJSQuote(current.ID)+" is deleted")
	}
	lead := callerID == rootID
	owner := current.OwnerID == callerID
	authorizeOwner := func() error {
		if !lead && !owner {
			return tools.NewTeamError(tools.TeamErrTaskUnauthorized, "task mutation requires its owner or Team Lead")
		}
		return nil
	}
	var next teamTaskSnapshot
	switch req.Action {
	case "claim":
		if current.OwnerID != "" && current.OwnerID != callerID {
			return zero, tools.NewTeamError(tools.TeamErrTaskAlreadyClaimed,
				"team task "+teamJSQuote(current.ID)+" is owned by another member")
		}
		if current.Status != "pending" {
			return zero, tools.NewTeamError(tools.TeamErrTaskBlocked,
				fmt.Sprintf("team task %s is %s; claim requires pending", teamJSQuote(current.ID), current.Status))
		}
		if !teamTaskReady(st.tasks, current) {
			return zero, tools.NewTeamError(tools.TeamErrTaskBlocked,
				"team task "+teamJSQuote(current.ID)+" has unfinished dependencies; complete them before claiming")
		}
		name := s.memberName(callerID, rootID)
		next = teamWithoutOwner(current)
		next.Status = "in_progress"
		next.OwnerID = callerID
		if name != callerID {
			next.OwnerName = name
		}
	case "release":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		if current.Status != "in_progress" {
			return zero, tools.NewTeamError(tools.TeamErrTaskInvalidTransition, "only an in-progress task can be released")
		}
		next = teamWithoutOwner(current)
		next.Status = "pending"
	case "edit":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		if !req.HasSubject && !req.HasDescription && !req.HasWriteScopes {
			return zero, tools.NewTeamError(tools.TeamErrInvalidArgument, "task edit requires subject, description, or write_scopes")
		}
		next = current
		if req.HasSubject {
			subject, err := teamRequiredText(req.Subject, "subject", teamMaxSubjectLen)
			if err != nil {
				return zero, err
			}
			next.Subject = subject
		}
		if req.HasDescription {
			description, err := teamRequiredText(req.Description, "description", teamMaxDescription)
			if err != nil {
				return zero, err
			}
			next.Description = description
		}
		if req.HasWriteScopes {
			scopes, err := teamNormalizeWriteScopes(req.WriteScopes)
			if err != nil {
				return zero, err
			}
			next.WriteScopes = scopes
		}
	case "set_dependencies":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		if !req.HasBlockedBy {
			return zero, tools.NewTeamError(tools.TeamErrInvalidArgument, "set_dependencies requires blocked_by")
		}
		deps, err := s.teamDependencies(req.BlockedBy, st, current.ID)
		if err != nil {
			return zero, err
		}
		next = current
		next.BlockedBy = deps
	case "complete":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		if current.Status != "in_progress" {
			return zero, tools.NewTeamError(tools.TeamErrTaskInvalidTransition, "only an in-progress task can complete")
		}
		next = current
		next.Status = "completed"
	case "reopen":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		if current.Status != "completed" {
			return zero, tools.NewTeamError(tools.TeamErrTaskInvalidTransition, "only a completed task can reopen")
		}
		next = teamWithoutOwner(current)
		next.Status = "pending"
	case "reassign":
		if !lead {
			return zero, tools.NewTeamError(tools.TeamErrLeadRequired, "only the Team Lead can reassign tasks")
		}
		if current.Status != "pending" && current.Status != "in_progress" {
			return zero, tools.NewTeamError(tools.TeamErrTaskInvalidTransition, "only a pending or in-progress task can be reassigned")
		}
		if !req.HasOwner {
			next = teamWithoutOwner(current)
			next.Status = "pending"
			break
		}
		if !teamTaskReady(st.tasks, current) {
			return zero, tools.NewTeamError(tools.TeamErrTaskBlocked, "team task "+teamJSQuote(current.ID)+" is blocked")
		}
		target := req.OwnerID
		var ownerName string
		if target == rootID {
			ownerName = s.memberName(rootID, rootID)
		} else if s.isDescendantOf(target, rootID) {
			name := s.memberName(target, rootID)
			if name != target {
				ownerName = name
			}
		} else {
			return zero, tools.NewTeamError(tools.TeamErrMemberNotFound,
				fmt.Sprintf("agent %s is not a continuable descendant of this task board's root", teamJSQuote(target)))
		}
		next = teamWithoutOwner(current)
		next.Status = "in_progress"
		next.OwnerID = target
		next.OwnerName = ownerName
	case "delete":
		if err := authorizeOwner(); err != nil {
			return zero, err
		}
		for i := range st.tasks {
			dep := st.tasks[i]
			if dep.Status == "deleted" || dep.ID == current.ID {
				continue
			}
			blocks := false
			for _, blockerID := range dep.BlockedBy {
				if blockerID == current.ID {
					blocks = true
					break
				}
			}
			if blocks {
				return zero, tools.NewTeamError(tools.TeamErrTaskHasDependents,
					fmt.Sprintf("team task %s still blocks %s", teamJSQuote(current.ID), teamJSQuote(dep.ID)))
			}
		}
		next = current
		next.Status = "deleted"
	default:
		return zero, tools.NewTeamError(tools.TeamErrInvalidArgument, "unsupported task action "+req.Action)
	}
	task := next
	task.Revision = current.Revision + 1
	if err := assertTeamGraphCandidate(st.tasks, task); err != nil {
		return zero, mapTeamGraphError(err)
	}
	if err := s.appendTeamTask(rootID, task); err != nil {
		return zero, err
	}
	return projectTeamTaskView(st.tasks, task), nil
}
