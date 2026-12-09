// Package store keeps the share definitions in one JSON file.
package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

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
	dec := json.NewDecoder(bytes.NewReader(data))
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

// Save replaces the state file atomically. It is private to root because it
// describes who may access what.
func (s *Store) Save(st model.State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return system.WriteAtomic(s.Path, append(data, '\n'), 0o600)
}
