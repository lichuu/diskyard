package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"diskyard/internal/declarative"
	"diskyard/internal/domain"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// applyExtraShareFlags applies the share flags beyond the basic ones:
// --nfs CLIENT,opts, --no-nfs, --no-smb, --hidden, masks, --previous-versions,
// --option and --no-option. Only flags given on the command line change the
// share.
func applyExtraShareFlags(cmd *cobra.Command, v *shareFlagValues, sh *domain.Share) error {
	f := cmd.Flags()
	if v.fromJSON != "" {
		return nil
	}
	if f.Changed("nfs") {
		if f.Changed("nfs-client") {
			return errors.New("give NFS clients with --nfs or --nfs-client, not both")
		}
		clients, err := parseNFSSpecs(v.nfsSpecs)
		if err != nil {
			return err
		}
		sh.NFS.Clients = clients
		sh.NFS.Enabled = len(clients) > 0
	}
	if v.noNFS {
		if f.Changed("nfs") || f.Changed("nfs-client") {
			return errors.New("cannot combine --no-nfs with NFS clients")
		}
		sh.NFS.Enabled = false
	}
	if f.Changed("no-smb") && v.noSMB {
		if f.Changed("smb") {
			return errors.New("cannot combine --no-smb with --smb")
		}
		sh.SMB.Enabled = false
	}
	if f.Changed("hidden") {
		if f.Changed("browseable") {
			return errors.New("cannot combine --hidden with --browseable")
		}
		sh.SMB.Browseable = !v.hidden
	}
	if f.Changed("create-mask") {
		sh.SMB.CreateMask = normalizeMask(v.createMask)
	}
	if f.Changed("directory-mask") {
		sh.SMB.DirectoryMask = normalizeMask(v.directoryMask)
	}
	if f.Changed("previous-versions") {
		sh.SMB.PreviousVersions = v.previousVersions
	}
	for _, o := range v.options {
		k, val, ok := strings.Cut(o, "=")
		k = strings.ToLower(strings.Join(strings.Fields(k), " "))
		if !ok || k == "" {
			return fmt.Errorf("--option %q: want NAME=VALUE", o)
		}
		if sh.SMB.Extra == nil {
			sh.SMB.Extra = map[string]string{}
		}
		sh.SMB.Extra[k] = strings.TrimSpace(val)
	}
	for _, k := range v.noOptions {
		k = strings.ToLower(strings.Join(strings.Fields(k), " "))
		if _, ok := sh.SMB.Extra[k]; !ok {
			return fmt.Errorf("--no-option %q: the share has no such extra option", k)
		}
		delete(sh.SMB.Extra, k)
	}
	return nil
}

// normalizeMask accepts 664 as well as 0664.
func normalizeMask(m string) string {
	m = strings.TrimSpace(m)
	if n, err := strconv.ParseUint(m, 8, 32); err == nil && n <= 0o777 && len(m) == 3 {
		return fmt.Sprintf("%04o", n)
	}
	return m
}

// parseNFSSpecs parses --nfs CLIENT[,ro|rw][,squash=all|root|none]
// [,async|sync][,anonuid=N][,anongid=N]. A client without ro is read-write.
func parseNFSSpecs(specs []string) ([]domain.NFSClient, error) {
	var out []domain.NFSClient
	for _, spec := range specs {
		parts := strings.Split(strings.TrimSpace(spec), ",")
		cl := domain.NFSClient{Host: strings.TrimSpace(parts[0]), Squash: domain.SquashRoot}
		if err := domain.ValidateNFSHost(cl.Host); err != nil {
			return nil, fmt.Errorf("--nfs %q: %w", spec, err)
		}
		seen := make(map[string]bool)
		for _, opt := range parts[1:] {
			key, val, assigned := strings.Cut(strings.TrimSpace(opt), "=")
			group := key
			switch key {
			case "ro", "rw", "async", "sync":
				if assigned {
					return nil, fmt.Errorf("--nfs %q: %s takes no value", spec, key)
				}
				if key == "ro" || key == "rw" {
					group = "ro/rw"
					cl.ReadOnly = key == "ro"
				} else {
					group = "async/sync"
					cl.Async = key == "async"
				}
			case "squash":
				if !isValidSquash(val) {
					return nil, fmt.Errorf("--nfs %q: squash must be all, root or none", spec)
				}
				cl.Squash = val
			case "anonuid", "anongid":
				n, err := strconv.Atoi(val)
				if err != nil {
					return nil, fmt.Errorf("--nfs %q: %s must be a number", spec, key)
				}
				if key == "anonuid" {
					cl.AnonUID = &n
				} else {
					cl.AnonGID = &n
				}
			default:
				return nil, fmt.Errorf("--nfs %q: unknown option %q (want ro, rw, async, sync, squash=, anonuid=, anongid=)", spec, opt)
			}
			if seen[group] {
				return nil, fmt.Errorf("--nfs %q: specify %s only once per client", spec, group)
			}
			seen[group] = true
		}
		out = append(out, cl)
	}
	return out, nil
}

// readShareJSON reads --from-json FILE (- for stdin): the whole share as
// API JSON. It is the only share flag then allowed besides output and
// connection flags.
func readShareJSON(cmd *cobra.Command, file, name string) (domain.Share, error) {
	var other []string
	cmd.Flags().Visit(func(fl *pflag.Flag) {
		switch fl.Name {
		case "from-json", "dry-run", "json", "url", "token", "disconnect":
		default:
			other = append(other, "--"+fl.Name)
		}
	})
	if len(other) > 0 {
		return domain.Share{}, fmt.Errorf("--from-json takes the whole share; drop %s", strings.Join(other, " "))
	}
	var r io.Reader
	if file == "-" {
		r = cmd.InOrStdin()
	} else {
		fh, err := os.Open(file)
		if err != nil {
			return domain.Share{}, err
		}
		defer fh.Close()
		r = fh
	}
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return domain.Share{}, fmt.Errorf("--from-json: %w", err)
	}
	if len(raw) > limit {
		return domain.Share{}, errors.New("--from-json: share exceeds 1 MiB")
	}
	var sh domain.Share
	if err := declarative.DecodeShareJSON(raw, &sh); err != nil {
		return domain.Share{}, fmt.Errorf("--from-json: %w", err)
	}
	if sh.Name == "" {
		sh.Name = name
	}
	if !strings.EqualFold(sh.Name, name) {
		return domain.Share{}, fmt.Errorf("--from-json names share %q, not %q (rename is not supported)", sh.Name, name)
	}
	return sh, nil
}

func (c *apiClient) disconnectShare(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/v1/shares/"+url.PathEscape(name)+"/disconnect", nil, nil)
}
