package system

import (
	"fmt"

	"diskyard/internal/model"
)

// levelChange says what a change of level means for who, in a sentence;
// "" when nothing changes.
func levelChange(who string, before, after Level) string {
	if before.Bits == after.Bits {
		return ""
	}
	switch after.Bits {
	case 7:
		return fmt.Sprintf("%s will be able to read and write here.", who)
	case 5:
		if before.Bits >= 0 && before.Bits&permW != 0 && before.Bits&permX != 0 {
			return fmt.Sprintf("%s will only be able to read here, no longer write.", who)
		}
		return fmt.Sprintf("%s will be able to read here.", who)
	case 0:
		return fmt.Sprintf("%s loses access.", who)
	}
	return fmt.Sprintf("%s will be able to do this here: %s.", who, after.Words)
}

func entryKey(e NamedPerm) string { return fmt.Sprintf("%s:%d", e.Kind, e.ID) }

func entryWho(e NamedPerm) string {
	if e.Kind == model.PermGroup {
		return "Members of group " + e.Name
	}
	return e.Name
}

func entryMap(list []NamedPerm) map[string]NamedPerm {
	m := map[string]NamedPerm{}
	for _, e := range list {
		m[entryKey(e)] = e
	}
	return m
}

// ChangeWords says in sentences what changes between two readings of the
// same folder: who gains or loses what, the owner and group, whether new
// files take the group, and what new files and folders inherit.
func ChangeWords(before, after FolderPerms) []string {
	var out []string
	add := func(s string) {
		if s != "" {
			out = append(out, s)
		}
	}
	if before.Owner.ID != after.Owner.ID {
		add(fmt.Sprintf("The owner changes from %s to %s.", before.Owner.Name, after.Owner.Name))
	}
	if before.Group.ID != after.Group.ID {
		add(fmt.Sprintf("The group changes from %s to %s.", before.Group.Name, after.Group.Name))
	}
	add(levelChange("The owner, "+after.Owner.Name+",", before.OwnerCan, after.OwnerCan))
	add(levelChange("Members of group "+after.Group.Name, before.groupEffective(), after.groupEffective()))
	b, a := entryMap(before.Entries), entryMap(after.Entries)
	for _, e := range after.Entries {
		if old, ok := b[entryKey(e)]; ok {
			add(levelChange(entryWho(e), old.Effective, e.Effective))
		} else {
			add(levelChange(entryWho(e), Level{Bits: -1}, e.Effective))
		}
	}
	for _, e := range before.Entries {
		if _, ok := a[entryKey(e)]; !ok {
			add(fmt.Sprintf("%s is taken off the access list, and gets what the group or everyone else gets.", entryWho(e)))
		}
	}
	add(levelChange("Everyone else", before.OthersCan, after.OthersCan))
	for _, e := range after.Entries {
		if e.CutByMask {
			add(fmt.Sprintf("%s is listed with %s, but the mask cuts that to %s.", entryWho(e), e.Words, e.Effective.Words))
		}
	}
	if before.NewFilesTakeGroup != after.NewFilesTakeGroup {
		if after.NewFilesTakeGroup {
			add(fmt.Sprintf("New files and folders made here will take this folder's group, %s.", after.Group.Name))
		} else {
			add("New files and folders made here will no longer take this folder's group; they take the group of whoever makes them.")
		}
	}
	switch {
	case before.Defaults != nil && after.Defaults == nil:
		add("New files and folders made here will no longer inherit an access list; they follow the settings of whoever makes them.")
	case after.Defaults != nil:
		var bd []NamedPerm
		if before.Defaults != nil {
			bd = before.Defaults.Entries
		}
		bm, am := entryMap(bd), entryMap(after.Defaults.Entries)
		for _, e := range after.Defaults.Entries {
			if old, ok := bm[entryKey(e)]; !ok || old.Effective.Bits != e.Effective.Bits {
				add(fmt.Sprintf("New files and folders made here will give %s %s.", inheritWho(e), e.Effective.Words))
			}
		}
		for _, e := range bd {
			if _, ok := am[entryKey(e)]; !ok {
				add(fmt.Sprintf("New files and folders made here will no longer list %s.", inheritWho(e)))
			}
		}
	}
	if before.Mode != after.Mode {
		add(fmt.Sprintf("The mode changes from %s to %s.", before.Mode, after.Mode))
	}
	return out
}

func inheritWho(e NamedPerm) string {
	if e.Kind == model.PermGroup {
		return "group " + e.Name
	}
	return e.Name
}
