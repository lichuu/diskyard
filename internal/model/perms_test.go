package model

import (
	"strings"
	"testing"
)

func TestPermChangeValidate(t *testing.T) {
	f := false
	ok := []PermChange{
		{OwnerCan: CanReadWrite},
		{Owner: "alice", Group: "family"},
		{NewFilesTakeGroup: &f},
		{Grant: []PermEntry{{Kind: PermUser, Name: "alice", Can: CanNothing}, {Kind: PermGroup, Name: "alice", Can: CanRead}}},
		{DefaultRevoke: []PermRef{{Kind: PermGroup, Name: "family"}}, Grant: []PermEntry{{Kind: PermGroup, Name: "family", Can: CanRead}}},
	}
	for _, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	many := make([]PermEntry, MaxPermEntries+1)
	for i := range many {
		many[i] = PermEntry{Kind: PermUser, Name: "u" + strings.Repeat("a", i%30) + string(rune('a'+i%26)), Can: CanRead}
	}
	for want, c := range map[string]PermChange{
		"nothing to change":           {},
		"owner: root can't":           {Owner: "root"},
		"group: root can't":           {Group: "root"},
		"user name \"1001\" must":     {Owner: "1001"},
		"must be rw, r or none":       {GroupCan: "rwx"},
		"kind \"other\"":              {Revoke: []PermRef{{Kind: "other", Name: "bob"}}},
		"named twice":                 {Grant: []PermEntry{{Kind: PermUser, Name: "bob", Can: CanRead}, {Kind: PermUser, Name: "bob", Can: CanReadWrite}}},
		"both added to and removed":   {Grant: []PermEntry{{Kind: PermUser, Name: "bob", Can: CanRead}}, Revoke: []PermRef{{Kind: PermUser, Name: "bob"}}},
		"none, not \"\"":              {Grant: []PermEntry{{Kind: PermUser, Name: "bob"}}},
		"root can't be given":         {DefaultGrant: []PermEntry{{Kind: PermGroup, Name: "root", Can: CanRead}}},
		"at most 64":                  {Grant: many},
		"user name \"Bad Name\" must": {Grant: []PermEntry{{Kind: PermUser, Name: "Bad Name", Can: CanRead}}},
	} {
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
}
