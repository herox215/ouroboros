package agents

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrArchivistAccounts is returned when attempting to assign platform accounts
// to the Archivist system agent.
var ErrArchivistAccounts = errors.New("the archivist cannot be assigned platform accounts")

// Change describes partial updates to an agent. Nil fields are left unchanged.
type Change struct {
	Accounts *[]string `json:"accounts,omitempty"`
}

// Update applies partial changes in c to agent id.
func (s *Store) Update(id string, c Change) error {
	var accs []string
	if c.Accounts != nil {
		if id == Archivist && len(*c.Accounts) > 0 {
			return ErrArchivistAccounts
		}
		var err error
		accs, err = normalizeAccounts(*c.Accounts)
		if err != nil {
			return err
		}
	}
	return s.change(func(f *file) error {
		at := slices.IndexFunc(f.Agents, func(e entry) bool { return e.ID == id })
		if at < 0 && !Builtin(id) {
			return fmt.Errorf("%w: %q", ErrUnknown, id)
		}
		if c.Accounts == nil {
			return nil
		}
		var e entry
		if at >= 0 {
			e = f.Agents[at]
		} else {
			e = entry{ID: id}
		}
		e.Accounts = accs
		switch {
		case at >= 0 && Builtin(id) && e.isDefault(id):
			f.Agents = slices.Delete(f.Agents, at, at+1)
		case at >= 0:
			f.Agents[at] = e
		case !e.isDefault(id):
			f.Agents = append(f.Agents, e)
		}
		return nil
	})
}

// RemoveAccount strips accountID from every agent in the store. Built-in agents
// that return to their defaults are pruned from the file.
func (s *Store) RemoveAccount(accountID string) error {
	id := strings.TrimSpace(accountID)
	if id == "" {
		return nil
	}
	return s.change(func(f *file) error {
		for i := range f.Agents {
			if len(f.Agents[i].Accounts) == 0 {
				continue
			}
			filtered := slices.DeleteFunc(slices.Clone(f.Agents[i].Accounts), func(a string) bool {
				return a == id
			})
			if len(filtered) == 0 {
				f.Agents[i].Accounts = nil
			} else {
				f.Agents[i].Accounts = filtered
			}
		}
		f.Agents = slices.DeleteFunc(f.Agents, func(e entry) bool {
			return Builtin(e.ID) && e.isDefault(e.ID)
		})
		return nil
	})
}

func normalizeAccounts(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("an account ID of an agent cannot be empty")
		}
		if err := validText("an account ID of an agent", id, maxModel, false); err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func (e entry) isDefault(id string) bool {
	return e.ID == id &&
		e.Name == "" &&
		e.Description == "" &&
		e.Soul == "" &&
		e.Access == "" &&
		e.Model == "" &&
		e.Effort == "" &&
		len(e.Accounts) == 0
}

func (a Agent) equal(b Agent) bool {
	return a.ID == b.ID &&
		a.Kind == b.Kind &&
		a.Name == b.Name &&
		a.Description == b.Description &&
		a.Soul == b.Soul &&
		a.Access == b.Access &&
		a.Model == b.Model &&
		a.Effort == b.Effort &&
		a.Reserved == b.Reserved &&
		slices.Equal(a.Accounts, b.Accounts)
}
