package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// Step states of a plan.
const (
	StepPending = "pending"
	StepRunning = "running"
	StepDone    = "done"
	StepWarn    = "warn" // done, with warnings
	StepFailed  = "failed"
)

var stepStates = []string{StepPending, StepRunning, StepDone, StepWarn, StepFailed}

const (
	maxSteps    = 30
	maxStepNote = 200
)

// PlanStep is one step of a plan.
type PlanStep struct {
	Text  string `json:"text"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
}

// Plan is the steps of an agent's task, as the agent set them. The last one stays after the task ends.
type Plan struct {
	Task  string     `json:"task"` // what the agent was at when it set the plan
	Steps []PlanStep `json:"steps"`
	At    int64      `json:"at"` // the last change, in ms
}

// Counts says how many steps are over and how many there are.
func (p Plan) Counts() (over, total int) {
	for _, s := range p.Steps {
		if s.State == StepDone || s.State == StepWarn || s.State == StepFailed {
			over++
		}
	}
	return over, len(p.Steps)
}

func planKey(agent string) string { return "plan:" + agent }

func (h *Hub) readPlan(agent string) (p Plan, found bool, err error) {
	v, err := h.Store.Setting(planKey(agent))
	if err != nil || v == "" {
		return p, false, err
	}
	return p, json.Unmarshal([]byte(v), &p) == nil, nil
}

func (h *Hub) writePlan(agent string, p Plan) error {
	p.At = store.Now()
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := h.Store.SetSetting(planKey(agent), string(data)); err != nil {
		return err
	}
	h.Changed()
	return nil
}

// plans reads the plan of every agent that has one.
func (h *Hub) plans() (map[string]Plan, error) {
	rows, err := h.Store.DB.Query("SELECT key, value FROM settings WHERE key LIKE 'plan:%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Plan{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		var p Plan
		if json.Unmarshal([]byte(v), &p) == nil && len(p.Steps) > 0 {
			out[strings.TrimPrefix(k, "plan:")] = p
		}
	}
	return out, rows.Err()
}

// planCLI runs `bridge plan` for an agent: set makes the plan of its current task, step moves one step along.
func (h *Hub) planCLI(agent string, r proto.CLIRequest) (string, error) {
	h.planMu.Lock()
	defer h.planMu.Unlock()
	switch r.Kind {
	case "set":
		if len(r.Steps) == 0 || len(r.Steps) > maxSteps {
			return "", fmt.Errorf("a plan has 1 to %d steps", maxSteps)
		}
		p := Plan{}
		for i, s := range r.Steps {
			t := Title(s)
			if t == "" {
				return "", fmt.Errorf("step %d has no words", i+1)
			}
			p.Steps = append(p.Steps, PlanStep{Text: t, State: StepPending})
		}
		// The title is the one the agent gives the task, never a piece of a message.
		p.Task = Title(r.Title)
		if err := h.writePlan(agent, p); err != nil {
			return "", err
		}
		return fmt.Sprintf("plan of %d steps set", len(p.Steps)), nil
	case "step":
		p, found, err := h.readPlan(agent)
		if err != nil {
			return "", err
		}
		if !found {
			return "", errors.New("you have no plan: `bridge plan set \"step 1\" \"step 2\"` first")
		}
		if r.ID < 1 || int(r.ID) > len(p.Steps) {
			return "", fmt.Errorf("there is no step %d: the plan has %d", r.ID, len(p.Steps))
		}
		if !slices.Contains(stepStates, r.State) {
			return "", fmt.Errorf("a state is one of %s", strings.Join(stepStates, ", "))
		}
		note := strings.Join(strings.Fields(r.Text), " ")
		if len([]rune(note)) > maxStepNote {
			note = string([]rune(note)[:maxStepNote-1]) + "…"
		}
		p.Steps[r.ID-1].State, p.Steps[r.ID-1].Note = r.State, note
		if r.State == StepRunning {
			oneRunning(p.Steps, int(r.ID)-1)
		}
		if err := h.writePlan(agent, p); err != nil {
			return "", err
		}
		over, total := p.Counts()
		return fmt.Sprintf("step %d is %s (%d of %d over)", r.ID, r.State, over, total), nil
	}
	return "", errors.New("`bridge plan set …` or `bridge plan step <n> <state> [note]`")
}

// oneRunning leaves only step keep running. A step before it that was running is taken to be done, as the agent has gone
// on; one after it goes back to waiting.
func oneRunning(steps []PlanStep, keep int) {
	for i := range steps {
		if i == keep || steps[i].State != StepRunning {
			continue
		}
		if i < keep {
			steps[i].State = StepDone
		} else {
			steps[i].State = StepPending
		}
	}
}

// OneRunning returns the steps with no more than one running, the last of them: a plan written before the rule held may
// have several.
func OneRunning(steps []PlanStep) []PlanStep {
	last := -1
	for i, s := range steps {
		if s.State == StepRunning {
			last = i
		}
	}
	out := append([]PlanStep(nil), steps...)
	if last >= 0 {
		oneRunning(out, last)
	}
	return out
}

// planReasonFresh is how old a plan may be and still say what the agent is at.
const planReasonFresh = 6 * time.Hour

// permissionReason is the line a permission card gives under its title: what Claude said the call is for, else the plan step that runs.
// A subagent's call gets no plan step: the step is the main task's. Nothing is better than a wrong reason, so it may be empty.
func (h *Hub) permissionReason(slug string, e proto.Event) string {
	if r := strings.Join(strings.Fields(e.Reason), " "); r != "" {
		return clipRunes(r, maxReason)
	}
	if e.FromSub {
		return ""
	}
	p, found, err := h.readPlan(slug)
	if err != nil || !found || time.Since(time.UnixMilli(p.At)) > planReasonFresh {
		return ""
	}
	steps := OneRunning(p.Steps)
	for i, s := range steps {
		if s.State != StepRunning {
			continue
		}
		text := strings.Join(strings.Fields(s.Text), " ")
		if task := strings.Join(strings.Fields(p.Task), " "); task != "" {
			return clipRunes(fmt.Sprintf("Step %d of %s: %s", i+1, task, text), maxReason)
		}
		return clipRunes(fmt.Sprintf("Step %d: %s", i+1, text), maxReason)
	}
	return ""
}

const maxReason = 200

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
