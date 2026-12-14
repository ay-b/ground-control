package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The decision log: what the owner decided, in chains of decisions that follow one another. A chain is only a label; entries link by id.

// Decision states that are stored. "deployed" is never stored: the hub derives it from the deploys table and the commits in Refs.
var decisionStates = []string{"decided", "changed", "merged"}

var replaceKinds = []string{"", "replaces", "replaces in part", "builds on", "refines", "adds to"}

var refKinds = []string{"msg", "q", "pr", "commit", "url"}

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// Ref points from a decision to where it came from or what became of it. Repo is the slug of the repository of a pr or commit.
type Ref struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	Repo  string `json:"repo,omitempty"`
}

// Decision is one entry of the log.
type Decision struct {
	ID          int64
	Project     string
	Chain       string
	Seq         int
	At          int64 // when it was entered, milliseconds
	Date        int64 // when it was decided: the time of its message when it has one, else At
	Title       string
	Decision    string
	Why         string
	State       string
	Replaces    int64 // 0: none
	ReplaceKind string
	Refs        []Ref
	Msg         int64
	Created     int64
	Updated     int64
}

// DecisionPatch is what UpdateDecision changes; a nil field stays as it is.
type DecisionPatch struct {
	Title, Decision, Why, State, Chain, ReplaceKind *string
	Replaces                                        *int64 // 0 clears
	Msg                                             *int64
	Refs                                            *[]Ref // replaces all refs
}

func oneOf(v string, list []string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// ValidRefs checks the shape of refs.
func ValidRefs(refs []Ref) error {
	for _, r := range refs {
		if !oneOf(r.Kind, refKinds) {
			return fmt.Errorf("a ref is %s", strings.Join(refKinds, ", "))
		}
		if strings.TrimSpace(r.Value) == "" || len(r.Value) > 500 {
			return errors.New("a ref needs a value")
		}
		switch r.Kind {
		case "pr", "commit":
			if r.Repo == "" {
				return fmt.Errorf("a %s ref needs its repository: %s:%s@repo", r.Kind, r.Kind, r.Value)
			}
			if r.Kind == "commit" && !shaRe.MatchString(r.Value) {
				return fmt.Errorf("%q is not a commit hash", r.Value)
			}
			if r.Kind == "pr" && strings.Trim(r.Value, "0123456789") != "" {
				return fmt.Errorf("%q is not a pull request number", r.Value)
			}
		default:
			if r.Repo != "" {
				return fmt.Errorf("a %s ref has no repository", r.Kind)
			}
		}
	}
	return nil
}

func (s *Store) knownProject(project string) error {
	if project == "righthand" {
		return nil
	}
	var one int
	if err := s.DB.QueryRow("SELECT 1 FROM agents WHERE slug = ?", project).Scan(&one); err != nil {
		return fmt.Errorf("there is no project %q", project)
	}
	return nil
}

// checkReplaces makes sure the entry that id replaces exists and that no chain of replaces comes back to id (0: a new entry).
func (s *Store) checkReplaces(id, replaces int64, kind string) error {
	if !oneOf(kind, replaceKinds) {
		return errors.New("--kind is replaces, replaces in part, builds on, refines or adds to")
	}
	if replaces == 0 {
		return nil
	}
	if replaces == id {
		return errors.New("an entry cannot replace itself")
	}
	seen := map[int64]bool{}
	for cur := replaces; cur != 0; {
		if cur == id || seen[cur] {
			return errors.New("that would make a cycle of replaces")
		}
		seen[cur] = true
		var next sql.NullInt64
		err := s.DB.QueryRow("SELECT replaces FROM decision_log WHERE id = ?", cur).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("there is no entry #%d to replace", cur)
		}
		if err != nil {
			return err
		}
		cur = next.Int64
	}
	return nil
}

func (s *Store) checkMsg(msg int64) error {
	if msg == 0 {
		return nil
	}
	var one int
	if err := s.DB.QueryRow("SELECT 1 FROM messages WHERE id = ?", msg).Scan(&one); err != nil {
		return fmt.Errorf("there is no message #%d", msg)
	}
	return nil
}

func (s *Store) nextSeq(project, chain string) (int, error) {
	var n int
	err := s.DB.QueryRow("SELECT COALESCE(MAX(seq), 0) + 1 FROM decision_log WHERE project = ? AND chain = ?", project, chain).Scan(&n)
	return n, err
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func orNoRefs(r []Ref) []Ref {
	if r == nil {
		return []Ref{}
	}
	return r
}

// AddDecision enters a decision and gives its id. Its Seq and times are set here.
func (s *Store) AddDecision(d Decision) (int64, error) {
	d.Title, d.Decision, d.Why, d.Chain = strings.TrimSpace(d.Title), strings.TrimSpace(d.Decision), strings.TrimSpace(d.Why), strings.TrimSpace(d.Chain)
	if d.State == "" {
		d.State = "decided"
	}
	switch {
	case d.Chain == "" || len(d.Chain) > 100:
		return 0, errors.New("--chain is needed, up to 100 characters")
	case d.Title == "" || len(d.Title) > 300:
		return 0, errors.New("--title is needed, up to 300 characters")
	case d.Decision == "":
		return 0, errors.New("--decision is needed")
	case len(d.Decision) > 20_000 || len(d.Why) > 20_000:
		return 0, errors.New("--decision and --why are up to 20000 characters")
	case !oneOf(d.State, decisionStates):
		return 0, errors.New("--state is decided, changed or merged")
	case d.Replaces == 0 && d.ReplaceKind != "":
		return 0, errors.New("--kind needs --replaces")
	}
	if err := s.knownProject(d.Project); err != nil {
		return 0, err
	}
	if d.Replaces != 0 && d.ReplaceKind == "" {
		d.ReplaceKind = "replaces"
	}
	if err := s.checkReplaces(0, d.Replaces, d.ReplaceKind); err != nil {
		return 0, err
	}
	if err := ValidRefs(d.Refs); err != nil {
		return 0, err
	}
	if err := s.checkMsg(d.Msg); err != nil {
		return 0, err
	}
	refs, err := json.Marshal(orNoRefs(d.Refs))
	if err != nil {
		return 0, err
	}
	seq, err := s.nextSeq(d.Project, d.Chain)
	if err != nil {
		return 0, err
	}
	now := Now()
	res, err := s.DB.Exec("INSERT INTO decision_log (project, chain, seq, at, title, decision, why, state, replaces, replace_kind, refs, msg, created, updated)"+
		" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", d.Project, d.Chain, seq, now, d.Title, d.Decision, d.Why, d.State,
		nullID(d.Replaces), d.ReplaceKind, string(refs), d.Msg, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateDecision changes the fields of entry id that the patch has.
func (s *Store) UpdateDecision(id int64, p DecisionPatch) error {
	cur, ok, err := s.Decision(id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("there is no entry #%d", id)
	}
	if p.Title != nil {
		cur.Title = strings.TrimSpace(*p.Title)
	}
	if p.Decision != nil {
		cur.Decision = strings.TrimSpace(*p.Decision)
	}
	if p.Why != nil {
		cur.Why = strings.TrimSpace(*p.Why)
	}
	if p.State != nil {
		cur.State = *p.State
	}
	if p.Msg != nil {
		cur.Msg = *p.Msg
	}
	if p.Refs != nil {
		cur.Refs = *p.Refs
	}
	if p.Replaces != nil {
		cur.Replaces = *p.Replaces
		if cur.Replaces == 0 {
			cur.ReplaceKind = ""
		} else if p.ReplaceKind == nil && cur.ReplaceKind == "" {
			cur.ReplaceKind = "replaces"
		}
	}
	if p.ReplaceKind != nil {
		cur.ReplaceKind = *p.ReplaceKind
	}
	chain := cur.Chain
	if p.Chain != nil {
		chain = strings.TrimSpace(*p.Chain)
	}
	switch {
	case chain == "" || len(chain) > 100:
		return errors.New("--chain is needed, up to 100 characters")
	case cur.Title == "" || len(cur.Title) > 300:
		return errors.New("--title is needed, up to 300 characters")
	case cur.Decision == "" || len(cur.Decision) > 20_000 || len(cur.Why) > 20_000:
		return errors.New("--decision is needed; --decision and --why are up to 20000 characters")
	case !oneOf(cur.State, decisionStates):
		return errors.New("--state is decided, changed or merged")
	case cur.Replaces == 0 && cur.ReplaceKind != "":
		return errors.New("--kind needs --replaces")
	}
	if err := s.checkReplaces(id, cur.Replaces, cur.ReplaceKind); err != nil {
		return err
	}
	if err := ValidRefs(cur.Refs); err != nil {
		return err
	}
	if err := s.checkMsg(cur.Msg); err != nil {
		return err
	}
	refs, err := json.Marshal(orNoRefs(cur.Refs))
	if err != nil {
		return err
	}
	seq := cur.Seq
	if chain != cur.Chain { // it goes to the end of the other chain
		if seq, err = s.nextSeq(cur.Project, chain); err != nil {
			return err
		}
	}
	_, err = s.DB.Exec("UPDATE decision_log SET title = ?, decision = ?, why = ?, state = ?, chain = ?, seq = ?, replaces = ?, replace_kind = ?, refs = ?, msg = ?, updated = ? WHERE id = ?",
		cur.Title, cur.Decision, cur.Why, cur.State, chain, seq, nullID(cur.Replaces), cur.ReplaceKind, string(refs), cur.Msg, Now(), id)
	return err
}

// RenameChain gives every entry of a chain a new label; the entries keep their text.
func (s *Store) RenameChain(project, from, to string) error {
	to = strings.TrimSpace(to)
	if to == "" || len(to) > 100 {
		return errors.New("the new chain name is up to 100 characters and not empty")
	}
	if to != from {
		var clash int
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM decision_log WHERE project = ? AND chain = ?", project, to).Scan(&clash); err != nil {
			return err
		}
		if clash > 0 {
			return fmt.Errorf("a chain %q exists already", to)
		}
	}
	res, err := s.DB.Exec("UPDATE decision_log SET chain = ?, updated = ? WHERE project = ? AND chain = ?", to, Now(), project, from)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("there is no chain %q", from)
	}
	return nil
}

// DeleteDecision removes an entry; entries that replaced it lose that link.
func (s *Store) DeleteDecision(id int64) error {
	res, err := s.DB.Exec("DELETE FROM decision_log WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("there is no entry #%d", id)
	}
	return nil
}

const decisionCols = `d.id, d.project, d.chain, d.seq, d.at, CASE WHEN d.msg > 0 AND m.id IS NOT NULL THEN m.created ELSE d.at END,
	d.title, d.decision, d.why, d.state, COALESCE(d.replaces, 0), d.replace_kind, d.refs, d.msg, d.created, d.updated
	FROM decision_log d LEFT JOIN messages m ON m.id = d.msg`

func scanDecisions(rows *sql.Rows) ([]Decision, error) {
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		var refs string
		if err := rows.Scan(&d.ID, &d.Project, &d.Chain, &d.Seq, &d.At, &d.Date, &d.Title, &d.Decision, &d.Why, &d.State,
			&d.Replaces, &d.ReplaceKind, &refs, &d.Msg, &d.Created, &d.Updated); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(refs), &d.Refs); err != nil {
			return nil, fmt.Errorf("decision #%d: %w", d.ID, err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Decision reads one entry.
func (s *Store) Decision(id int64) (Decision, bool, error) {
	rows, err := s.DB.Query("SELECT "+decisionCols+" WHERE d.id = ?", id)
	if err != nil {
		return Decision{}, false, err
	}
	list, err := scanDecisions(rows)
	if err != nil || len(list) == 0 {
		return Decision{}, false, err
	}
	return list[0], true, nil
}

// ListDecisions lists entries by project, chain and order in the chain; an empty project or chain is no filter.
func (s *Store) ListDecisions(project, chain string) ([]Decision, error) {
	rows, err := s.DB.Query("SELECT "+decisionCols+" WHERE (?1 = '' OR d.project = ?1) AND (?2 = '' OR d.chain = ?2) ORDER BY d.project, d.chain, d.seq, d.id",
		project, chain)
	if err != nil {
		return nil, err
	}
	return scanDecisions(rows)
}
