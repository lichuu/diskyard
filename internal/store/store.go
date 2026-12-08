// Package store keeps the share definitions in one JSON file.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

type Store struct {
	Path string
}

// Load reads the state. A missing file is a fresh install and gives an empty
// state at revision 0. Anything else that goes wrong is an error: treating a
// damaged file as empty would make the next save delete every share.
func (s *Store) Load() (model.State, error) {
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return model.State{Shares: []model.Share{}}, nil
	}
	if err != nil {
		return model.State{}, err
	}
	// Decoded through a pointer because a file holding just "null" decodes
	// into a struct without error, and would read as an empty state.
	var p *model.State
	dec := json.NewDecoder(bytes.NewReader(dropRetiredFields(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return model.State{}, fmt.Errorf("state file %s is damaged: %w", s.Path, err)
	}
	if p == nil {
		return model.State{}, fmt.Errorf("state file %s is damaged: it holds null", s.Path)
	}
	st := *p
	if _, err := dec.Token(); err != io.EOF {
		return model.State{}, fmt.Errorf("state file %s is damaged: unexpected data after the JSON value", s.Path)
	}
	if st.Revision < 0 {
		return model.State{}, fmt.Errorf("state file %s is damaged: negative revision", s.Path)
	}
	if st.Shares == nil {
		st.Shares = []model.Share{}
	}
	return st, nil
}

// retiredSMBFields are share SMB settings an earlier build wrote and this
// one no longer has. Load drops them instead of refusing the file, so they
// are gone after the next save. Any other unknown field is still damage.
var retiredSMBFields = []string{"timeMachine", "timeMachineMaxGB"}

// dropRetiredFields returns data without retiredSMBFields in any share's
// smb object, or data unchanged when there is nothing to drop or it does not
// have the expected shape (the strict decode then reports what is wrong).
// Keys are matched without regard to case, as encoding/json matches them.
func dropRetiredFields(data []byte) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil {
		return data
	}
	var shares []map[string]json.RawMessage
	if json.Unmarshal(doc["shares"], &shares) != nil {
		return data
	}
	changed := false
	for _, sh := range shares {
		var smb map[string]json.RawMessage
		if json.Unmarshal(sh["smb"], &smb) != nil || smb == nil {
			continue
		}
		dropped := false
		for k := range smb {
			for _, r := range retiredSMBFields {
				if strings.EqualFold(k, r) {
					delete(smb, k)
					dropped = true
				}
			}
		}
		if !dropped {
			continue
		}
		raw, err := json.Marshal(smb)
		if err != nil {
			return data
		}
		sh["smb"], changed = raw, true
	}
	if !changed {
		return data
	}
	raw, err := json.Marshal(shares)
	if err != nil {
		return data
	}
	doc["shares"] = raw
	out, err := json.Marshal(doc)
	if err != nil {
		return data
	}
	return out
}

// Save replaces the state file atomically. It is private to root because it
// describes who may access what.
func (s *Store) Save(st model.State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return system.WriteAtomic(s.Path, append(data, '\n'), 0o600)
}
