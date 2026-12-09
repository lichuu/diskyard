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
		"changes nothing":           {},
		"owner: diskyard does not":  {Owner: "root"},
		"group: diskyard does not":  {Group: "root"},
		"not a valid name":          {Owner: "1001"},
		"is not rw, r or none":      {GroupCan: "rwx"},
		"kind \"other\"":            {Revoke: []PermRef{{Kind: "other", Name: "bob"}}},
		"named twice":               {Grant: []PermEntry{{Kind: PermUser, Name: "bob", Can: CanRead}, {Kind: PermUser, Name: "bob", Can: CanReadWrite}}},
		"both given access":         {Grant: []PermEntry{{Kind: PermUser, Name: "bob", Can: CanRead}}, Revoke: []PermRef{{Kind: PermUser, Name: "bob"}}},
		"\"\" is not rw":            {Grant: []PermEntry{{Kind: PermUser, Name: "bob"}}},
		"root can always":           {DefaultGrant: []PermEntry{{Kind: PermGroup, Name: "root", Can: CanRead}}},
		"at most 64":                {Grant: many},
		"user name \"Bad Name\" is": {Grant: []PermEntry{{Kind: PermUser, Name: "Bad Name", Can: CanRead}}},
	} {
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
}
