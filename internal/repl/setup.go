package repl

import (
	"regexp"
	"strings"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// SetupStep is one thing a person does on the copy's server before the
// first run: what it is for, and the command to type there as root.
type SetupStep struct {
	Text    string `json:"text"`
	Command string `json:"command"`
}

// ZFSAllow is the permission set the copy's account needs on the parent
// of the copy's dataset (zfs-allow(8)): receive to receive, create to make
// the copy's dataset on the first run, and mount, which zfs-allow(8) says
// create and receive need, although a copy received with -u is never
// mounted. destroy, which also needs mount, only when the copy is pruned.
func ZFSAllow(prune bool) string {
	if prune {
		return "create,destroy,mount,receive"
	}
	return "create,mount,receive"
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@,=+-]+$`)

// word shows s as one shell word, quoted only when it needs to be. No
// value in a step starts with a dash (validation sees to that), so the
// options are diskyard's own.
func word(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return model.ShellQuote(s)
}

// Setup is what a person does once, as root, before the first run: on the
// copy's server for a copy elsewhere (the account, diskyard's key with
// restrict, the parent dataset and its zfs allow, or the Btrfs folder), or
// here for a copy on this server. kind is zfs or btrfs; pub is diskyard's
// public key line. Every value in it passed model validation.
func Setup(t system.ReplicationTarget, kind, pub string, prune bool) []SetupStep {
	var out []SetupStep
	add := func(text string, words ...string) {
		q := make([]string, len(words))
		for i, w := range words {
			q[i] = word(w)
		}
		out = append(out, SetupStep{Text: text, Command: strings.Join(q, " ")})
	}
	raw := func(text, command string) { out = append(out, SetupStep{Text: text, Command: command}) }
	if !t.Local() {
		u := t.User
		home := "~" + u
		if u == "root" {
			home = "/root"
		} else {
			// The password * matches nothing, yet is not "locked" (!),
			// which sshd refuses for every login when it does not use PAM.
			add("Make the account diskyard signs in as. It needs a shell, since ssh runs each command through it, and no password that works.",
				"useradd", "--system", "--create-home", "--shell", "/bin/sh", "--password", "*", u)
		}
		raw("Let diskyard's key in, and nothing else: restrict turns off forwarding, a terminal and the other extras of a login.",
			"install -d -m 700 -o "+u+" -g "+u+" "+home+"/.ssh && echo "+model.ShellQuote("restrict "+strings.TrimSpace(pub))+" >> "+home+"/.ssh/authorized_keys && chown "+u+": "+home+"/.ssh/authorized_keys && chmod 600 "+home+"/.ssh/authorized_keys")
	}
	switch kind {
	case "zfs":
		parent := parentOf(t.Dataset)
		add("Make the dataset the copy goes under, if it is not there. Do not make "+t.Dataset+" itself: the first run makes it.",
			"zfs", "create", "-p", parent)
		if !t.Local() && t.User != "root" {
			add("Let the account receive copies under it, with only the permissions receiving needs (zfs-allow(8), zfs-receive(8)).",
				"zfs", "allow", "-u", t.User, ZFSAllow(prune), parent)
		}
	case "btrfs":
		add("Make the Btrfs subvolume the copies go in, if it is not there. It must be a subvolume of its own, on Btrfs.",
			"btrfs", "subvolume", "create", t.Path)
	}
	return out
}

// SetupNote is what a person should know about the copy's server before
// setting it up; "" when nothing.
func SetupNote(t system.ReplicationTarget, kind string) string {
	switch {
	case t.Local():
		return "The copy is on this server: no account or key is needed. Best on another pool or disk than the share's."
	case kind == "btrfs" && t.User != "root":
		return "btrfs receive needs root on the copy's server, so this target's user must be root. The key is still limited by restrict, but an account that can receive can change anything there."
	case kind == "btrfs":
		return "btrfs receive needs root on the copy's server, so diskyard signs in as root there. The key is limited by restrict, but an account that can receive can change anything there: keep that server for copies."
	case t.User == "root":
		return "diskyard signs in as root on the copy's server. An account of its own with zfs allow (the steps without root) is safer: it can then only receive under one dataset."
	}
	return "The account can only make datasets under " + parentOf(t.Dataset) + " and receive into them: zfs allow gives it nothing else, and the account has no password."
}
