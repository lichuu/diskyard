package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"diskyard/internal/domain"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// applyV1ExtraFlags applies the V1 share flags that have no V2 spelling:
// --nfs CLIENT,opts, --no-nfs, --no-smb, --hidden, masks, --previous-versions,
// --option and --no-option. Only flags given on the command line change the
// share.
func applyV1ExtraFlags(cmd *cobra.Command, v *shareFlagValues, sh *domain.Share) error {
	f := cmd.Flags()
	if v.fromJSON != "" {
		return nil
	}
	if f.Changed("nfs-snapshots") && v.nfsSnapshots {
		return errors.New("--nfs-snapshots: letting NFS clients browse snapshots is not available in diskyard 2; Windows clients can use --previous-versions, and anyone can browse snapshots with `diskyard snapshot ls`")
	}
	if f.Changed("nfs") {
		if f.Changed("nfs-client") {
			return errors.New("give NFS clients with --nfs or --nfs-client, not both")
		}
		clients, err := parseV1NFSSpecs(v.nfsV1)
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
		sh.NFS = domain.NFSConfig{}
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

// normalizeMask accepts V1's 664 as well as 0664.
func normalizeMask(m string) string {
	m = strings.TrimSpace(m)
	if n, err := strconv.ParseUint(m, 8, 32); err == nil && n <= 0o777 && len(m) == 3 {
		return fmt.Sprintf("%04o", n)
	}
	return m
}

// parseV1NFSSpecs parses V1's --nfs CLIENT[,ro|rw][,squash=all|root|none]
// [,async|sync][,anonuid=N][,anongid=N]. A client without ro is read-write,
// as in V1.
func parseV1NFSSpecs(specs []string) ([]domain.NFSClient, error) {
	var out []domain.NFSClient
	for _, spec := range specs {
		parts := strings.Split(strings.TrimSpace(spec), ",")
		cl := domain.NFSClient{Host: strings.TrimSpace(parts[0]), Squash: domain.SquashRoot}
		if err := domain.ValidateNFSHost(cl.Host); err != nil {
			return nil, fmt.Errorf("--nfs %q: %w", spec, err)
		}
		for _, opt := range parts[1:] {
			key, val, _ := strings.Cut(strings.TrimSpace(opt), "=")
			switch key {
			case "ro":
				cl.ReadOnly = true
			case "rw":
				cl.ReadOnly = false
			case "async":
				cl.Async = true
			case "sync":
				cl.Async = false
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
		}
		out = append(out, cl)
	}
	return out, nil
}

// readShareJSON reads V1's --from-json FILE (- for stdin): the whole share as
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
	dec := json.NewDecoder(io.LimitReader(r, 1<<20))
	dec.DisallowUnknownFields()
	var sh domain.Share
	if err := dec.Decode(&sh); err != nil {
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
