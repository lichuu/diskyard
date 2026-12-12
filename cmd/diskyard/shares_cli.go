package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"diskyard/internal/agent"
	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const defaultAPIURL = "http://127.0.0.1:8480"

// cliClientOpts holds HTTP connection and output options shared across API-backed CLI commands.
type cliClientOpts struct {
	baseURL string
	token   string
	asJSON  bool
	// local, when set, serves requests in this process through the API's
	// own routes (see localTransport) unless --url, --token, DISKYARD_URL or
	// DISKYARD_TOKEN asks for a running server.
	local *localTransport
}

// shareBackend is where share create/edit/delete/preview go: the HTTP API or
// the local database and host agent.
type shareBackend interface {
	findShare(ctx context.Context, name string) (domain.Share, error)
	previewShare(ctx context.Context, sh domain.Share) (sharePreviewResponse, error)
	saveShare(ctx context.Context, sh domain.Share, create bool) (shareMutationResponse, error)
	deleteShare(ctx context.Context, sh domain.Share) (domain.ApplyResult, error)
}

func (o *cliClientOpts) backend(cmd *cobra.Command) shareBackend {
	return o.resolve(cmd)
}

func (c *apiClient) saveShare(ctx context.Context, sh domain.Share, create bool) (shareMutationResponse, error) {
	var res shareMutationResponse
	if create {
		return res, c.doJSON(ctx, http.MethodPost, "/api/v1/shares", sh, &res)
	}
	return res, c.doJSON(ctx, http.MethodPut, "/api/v1/shares/"+url.PathEscape(sh.Name), sh, &res)
}

func (c *apiClient) deleteShare(ctx context.Context, sh domain.Share) (domain.ApplyResult, error) {
	q := url.Values{}
	q.Set("revision", strconv.FormatInt(sh.Revision, 10))
	q.Set("id", sh.ID)
	var res domain.ApplyResult
	err := c.doJSON(ctx, http.MethodDelete, "/api/v1/shares/"+url.PathEscape(sh.Name)+"?"+q.Encode(), nil, &res)
	return res, err
}

func bindClientFlags(cmd *cobra.Command, opts *cliClientOpts) {
	cmd.PersistentFlags().StringVar(&opts.baseURL, "url", "", "Diskyard API base URL (overrides DISKYARD_URL, default http://127.0.0.1:8480)")
	cmd.PersistentFlags().StringVar(&opts.token, "token", "", "Diskyard API bearer token (overrides DISKYARD_TOKEN)")
	cmd.PersistentFlags().BoolVar(&opts.asJSON, "json", false, "Output machine-readable JSON")
}

func (o *cliClientOpts) resolve(cmd *cobra.Command) *apiClient {
	if o.local != nil && !o.hasExplicitAPI(cmd) {
		return o.local.client()
	}
	baseURL := strings.TrimSpace(o.baseURL)
	if baseURL == "" && cmd != nil {
		if f := cmd.Flags().Lookup("url"); f != nil && f.Value.String() != "" {
			baseURL = strings.TrimSpace(f.Value.String())
		}
	}
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("DISKYARD_URL"))
	}
	if baseURL == "" {
		baseURL = defaultAPIURL
	}

	token := strings.TrimSpace(o.token)
	if token == "" && cmd != nil {
		if f := cmd.Flags().Lookup("token"); f != nil && f.Value.String() != "" {
			token = strings.TrimSpace(f.Value.String())
		}
	}
	if token == "" {
		token = strings.TrimSpace(os.Getenv("DISKYARD_TOKEN"))
	}

	return &apiClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (o *cliClientOpts) wantJSON(cmd *cobra.Command) bool {
	if o.asJSON {
		return true
	}
	if cmd != nil {
		if f := cmd.Flags().Lookup("json"); f != nil {
			v, err := strconv.ParseBool(f.Value.String())
			if err == nil && v {
				return true
			}
		}
	}
	return false
}

func (o *cliClientOpts) hasExplicitAPI(cmd *cobra.Command) bool {
	if strings.TrimSpace(o.baseURL) != "" || strings.TrimSpace(o.token) != "" {
		return true
	}
	if cmd != nil {
		if f := cmd.Flags().Lookup("url"); f != nil && f.Changed && strings.TrimSpace(f.Value.String()) != "" {
			return true
		}
		if f := cmd.Flags().Lookup("token"); f != nil && f.Changed && strings.TrimSpace(f.Value.String()) != "" {
			return true
		}
	}
	return strings.TrimSpace(os.Getenv("DISKYARD_URL")) != "" || strings.TrimSpace(os.Getenv("DISKYARD_TOKEN")) != ""
}

type apiClient struct {
	baseURL string
	token   string
	http    *http.Client
	// local is set when the requests are served in this process; errors then
	// read as the command's own, not as a failed HTTP request.
	local bool
}

type apiError struct {
	Status int
	Detail string
}

func (e *apiError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("API request failed (HTTP %d): %s", e.Status, e.Detail)
	}
	return fmt.Sprintf("API request failed (HTTP %d)", e.Status)
}

func (c *apiClient) doJSON(ctx context.Context, method, path string, reqBody, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("contact %s: %w", c.baseURL, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		detail := parseAPIErrorDetail(raw)
		if c.local && detail != "" {
			return errors.New(detail)
		}
		return &apiError{Status: resp.StatusCode, Detail: detail}
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func parseAPIErrorDetail(raw []byte) string {
	var problem struct {
		Title  string `json:"title"`
		Detail string `json:"detail"`
		Error  string `json:"error"`
		Errors []struct {
			Location string `json:"location"`
			Message  string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &problem) == nil {
		if len(problem.Errors) > 0 && problem.Errors[0].Message != "" {
			if problem.Detail != "" {
				return problem.Detail + ": " + problem.Errors[0].Message
			}
			return problem.Errors[0].Message
		}
		if problem.Detail != "" {
			return problem.Detail
		}
		if problem.Error != "" {
			return problem.Error
		}
		if problem.Title != "" {
			return problem.Title
		}
	}
	return strings.TrimSpace(string(raw))
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

type shareListResponse struct {
	Shares  []domain.Share `json:"shares"`
	SMBText string         `json:"smbText"`
	NFSText string         `json:"nfsText"`
}

type shareMutationResponse struct {
	Share    domain.Share `json:"share"`
	Warnings []string     `json:"warnings"`
}

type sharePreviewResponse struct {
	SMBText string `json:"smbText"`
	NFSText string `json:"nfsText"`
}

func (c *apiClient) listShares(ctx context.Context) (shareListResponse, error) {
	var out shareListResponse
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/shares", nil, &out)
	if out.Shares == nil {
		out.Shares = []domain.Share{}
	}
	return out, err
}

func (c *apiClient) findShare(ctx context.Context, name string) (domain.Share, error) {
	list, err := c.listShares(ctx)
	if err != nil {
		return domain.Share{}, err
	}
	for _, sh := range list.Shares {
		if strings.EqualFold(sh.Name, name) {
			return sh, nil
		}
	}
	return domain.Share{}, fmt.Errorf("share %q not found", name)
}

func (c *apiClient) previewShare(ctx context.Context, sh domain.Share) (sharePreviewResponse, error) {
	var out sharePreviewResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/shares/preview", sh, &out)
	return out, err
}

// NewShareCommand returns the HTTP-backed `share` (alias `shares`) command tree
// supporting list, create, edit (partial flag updates preserving untouched fields),
// delete (with automatic id+revision fetch), and --dry-run preview.
func NewShareCommand() *cobra.Command {
	opts := &cliClientOpts{}
	cmd := &cobra.Command{
		Use:     "share",
		Aliases: []string{"shares"},
		Short:   "Manage SMB/NFS shares via the Diskyard API",
	}
	bindClientFlags(cmd, opts)
	cmd.AddCommand(
		newShareListCmd(opts),
		newShareCreateCmd(opts),
		newShareEditCmd(opts),
		newShareDeleteCmd(opts),
	)
	return cmd
}

func newShareListCmd(opts *cliClientOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured SMB/NFS shares",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := opts.resolve(cmd)
			res, err := client.listShares(cmd.Context())
			if err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), res.Shares)
			}
			return renderSharesTable(cmd.OutOrStdout(), res.Shares)
		},
	}
}

func renderSharesTable(w io.Writer, shares []domain.Share) error {
	if len(shares) == 0 {
		_, err := fmt.Fprintln(w, "No shares configured.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tPATH\tSMB\tNFS\tCOMMENT")
	for _, sh := range shares {
		smb := "off"
		if sh.SMB.Enabled {
			smb = sh.SMB.Access
			if len(sh.SMB.Users) > 0 {
				smb += fmt.Sprintf(" (%d users)", len(sh.SMB.Users))
			}
		}
		nfs := "off"
		if sh.NFS.Enabled {
			nfs = fmt.Sprintf("%d client(s)", len(sh.NFS.Clients))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", sh.Name, sh.Path, smb, nfs, sh.Comment)
	}
	return tw.Flush()
}

type shareFlagValues struct {
	path             string
	comment          string
	access           string
	users            []string
	public           bool
	private          bool
	rwUsers          []string
	roUsers          []string
	smbEnabled       bool
	browseable       bool
	recycle          bool
	recycleDays      int
	timeMachine      bool
	timeMachineMaxGB int
	windowsACLs      bool
	audit            bool
	forceUser        string
	forceGroup       string
	nfsClients       []string
	dryRun           bool
	// V1 flags (see applyV1ExtraFlags).
	nfsV1            []string
	noNFS            bool
	noSMB            bool
	nfsSnapshots     bool
	hidden           bool
	createMask       string
	directoryMask    string
	previousVersions bool
	options          []string
	noOptions        []string
	disconnect       bool
	fromJSON         string
}

func bindShareMutationFlags(cmd *cobra.Command, v *shareFlagValues, isCreate bool) {
	cmd.Flags().StringVar(&v.path, "path", "", "Absolute directory path on the host")
	cmd.Flags().StringVar(&v.comment, "comment", "", "Share description")
	cmd.Flags().StringVar(&v.access, "access", domain.AccessPublic, "SMB access mode (public|readonly|secure|private)")
	cmd.Flags().StringSliceVar(&v.users, "users", nil, "Per-user SMB permissions (e.g. alice:rw,bob:ro)")
	cmd.Flags().BoolVar(&v.public, "public", false, "Guest SMB access (V1 form of --access public)")
	cmd.Flags().BoolVar(&v.private, "private", false, "SMB access for listed users only (V1 form of --access private)")
	cmd.Flags().StringSliceVar(&v.rwUsers, "rw", nil, "User with read-write SMB access (V1 form, repeatable)")
	cmd.Flags().StringSliceVar(&v.roUsers, "ro", nil, "User with read-only SMB access (V1 form, repeatable)")
	cmd.Flags().BoolVar(&v.smbEnabled, "smb", true, "Enable SMB (Samba) export")
	cmd.Flags().BoolVar(&v.browseable, "browseable", true, "Show share in SMB browse lists")
	cmd.Flags().BoolVar(&v.recycle, "recycle", false, "Enable Samba recycle bin")
	cmd.Flags().IntVar(&v.recycleDays, "recycle-days", 0, "Recycle bin retention in days (0 = keep indefinitely)")
	cmd.Flags().BoolVar(&v.timeMachine, "time-machine", false, "Enable Apple Time Machine support")
	cmd.Flags().IntVar(&v.timeMachineMaxGB, "time-machine-max-gb", 0, "Optional Time Machine quota in GB")
	cmd.Flags().BoolVar(&v.windowsACLs, "windows-acls", false, "Enable Windows NT ACL mapping")
	cmd.Flags().BoolVar(&v.audit, "audit", false, "Enable Samba full_audit logging")
	cmd.Flags().StringVar(&v.forceUser, "force-user", "", "Force SMB operations to run as this Unix user")
	cmd.Flags().StringVar(&v.forceGroup, "force-group", "", "Force SMB operations to run as this Unix group")
	cmd.Flags().StringArrayVar(&v.nfsV1, "nfs", nil, "Export over NFS to CLIENT[,ro][,squash=all|root|none][,async][,anonuid=N][,anongid=N] (repeatable; on edit, replaces the client list)")
	cmd.Flags().StringSliceVar(&v.nfsClients, "nfs-client", nil, "NFS client spec <host>[:ro|rw[:root|none|all]] (repeatable)")
	cmd.Flags().BoolVar(&v.dryRun, "dry-run", false, "Preview rendered Samba and NFS config without applying changes")
	cmd.Flags().BoolVar(&v.noSMB, "no-smb", false, "Do not share over SMB")
	cmd.Flags().BoolVar(&v.nfsSnapshots, "nfs-snapshots", false, "Let NFS clients browse snapshots (not available in diskyard 2)")
	cmd.Flags().BoolVar(&v.hidden, "hidden", false, "Hide from network browsing (--hidden=false shows it)")
	cmd.Flags().StringVar(&v.createMask, "create-mask", "", "Mode for new files, e.g. 0664 (\"\" clears)")
	cmd.Flags().StringVar(&v.directoryMask, "directory-mask", "", "Mode for new folders, e.g. 0775 (\"\" clears)")
	cmd.Flags().BoolVar(&v.previousVersions, "previous-versions", false, "Show snapshots as Windows Previous Versions")
	cmd.Flags().StringArrayVar(&v.options, "option", nil, "Extra Samba option NAME=VALUE (repeatable; adds or replaces)")
	cmd.Flags().StringVar(&v.fromJSON, "from-json", "", "The whole share as API JSON (- for stdin); not with other flags")
	cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "recycle-bin" { // V1 spelling
			name = "recycle"
		}
		return pflag.NormalizedName(name)
	})
	if !isCreate {
		cmd.Flags().BoolVar(&v.noNFS, "no-nfs", false, "Stop exporting over NFS")
		cmd.Flags().StringArrayVar(&v.noOptions, "no-option", nil, "Remove an extra Samba option (repeatable)")
		cmd.Flags().BoolVar(&v.disconnect, "disconnect", false, "Close the share's SMB sessions after saving, so the change applies to everyone now")
	}
}

// applyV1ShareFlags folds the V1 forms --public, --private, --rw and --ro into
// --access and --users (marking them changed), so create and edit handle one
// spelling. Contradictory combinations are refused before any request.
func applyV1ShareFlags(cmd *cobra.Command, v *shareFlagValues, creating bool) error {
	f := cmd.Flags()
	public, private := f.Changed("public"), f.Changed("private")
	hasRWRO := f.Changed("rw") || f.Changed("ro")
	if (public && !v.public) || (private && !v.private) {
		return errors.New("--public and --private take no value; use --access to choose a mode")
	}
	switch {
	case public && private:
		return errors.New("cannot combine --public and --private")
	case f.Changed("access") && (public || private):
		return errors.New("cannot combine --access with --public or --private")
	case f.Changed("users") && hasRWRO:
		return errors.New("cannot combine --users with --rw or --ro")
	case public && hasRWRO:
		return errors.New("--public cannot be combined with --rw or --ro")
	}
	if hasRWRO {
		seen := map[string]bool{}
		var spec []string
		for _, l := range []struct {
			perm  string
			names []string
		}{{domain.PermRW, v.rwUsers}, {domain.PermRO, v.roUsers}} {
			for _, u := range l.names {
				u = strings.TrimSpace(u)
				if seen[u] {
					return fmt.Errorf("user %q given more than once in --rw/--ro", u)
				}
				seen[u] = true
				spec = append(spec, u+":"+l.perm)
			}
		}
		if err := f.Set("users", strings.Join(spec, ",")); err != nil {
			return err
		}
	}
	mode := ""
	switch {
	case public:
		mode = domain.AccessPublic
	// V1 add defaulted to private even when the caller forgot the user list.
	// Keep that validation failure instead of falling back to V2's public default.
	case private, creating && (cmd.CalledAs() == "add" || hasRWRO) && !f.Changed("access"):
		mode = domain.AccessPrivate
	}
	if mode != "" {
		return f.Set("access", mode)
	}
	return nil
}

func newShareCreateCmd(opts *cliClientOpts) *cobra.Command {
	v := &shareFlagValues{}
	cmd := &cobra.Command{
		Use:     "create <name>",
		Aliases: []string{"add"},
		Short:   "Create an SMB/NFS share (supports --dry-run preview)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if v.fromJSON != "" {
				sh, err := readShareJSON(cmd, v.fromJSON, args[0])
				if err != nil {
					return err
				}
				return createShare(cmd, opts, v, sh)
			}
			if v.path == "" {
				return errors.New(`required flag "path" not set`)
			}
			if err := applyV1ShareFlags(cmd, v, true); err != nil {
				return err
			}
			users, err := parseUsersSpec(v.users)
			if err != nil {
				return err
			}
			nfsClients, err := parseNFSClients(v.nfsClients)
			if err != nil {
				return err
			}
			nfsEnabled := len(nfsClients) > 0

			sh := domain.Share{
				Name:    args[0],
				Path:    v.path,
				Comment: v.comment,
				SMB: domain.SMBConfig{
					Enabled:              v.smbEnabled,
					Browseable:           v.browseable,
					Access:               v.access,
					Users:                users,
					ForceUser:            v.forceUser,
					ForceGroup:           v.forceGroup,
					RecycleBin:           v.recycle,
					RecycleRetentionDays: v.recycleDays,
					TimeMachine:          v.timeMachine,
					TimeMachineMaxGB:     v.timeMachineMaxGB,
					WindowsACLs:          v.windowsACLs,
					Audit:                v.audit,
				},
				NFS: domain.NFSConfig{
					Enabled: nfsEnabled,
					Clients: nfsClients,
				},
			}
			if err := applyV1ExtraFlags(cmd, v, &sh); err != nil {
				return err
			}
			return createShare(cmd, opts, v, sh)
		},
	}
	bindShareMutationFlags(cmd, v, true)
	return cmd
}

func createShare(cmd *cobra.Command, opts *cliClientOpts, v *shareFlagValues, sh domain.Share) error {
	if err := sh.Validate(); err != nil {
		return err
	}
	backend := opts.backend(cmd)
	if v.dryRun {
		preview, err := backend.previewShare(cmd.Context(), sh)
		if err != nil {
			return err
		}
		return printSharePreview(cmd.OutOrStdout(), preview, opts.wantJSON(cmd))
	}
	res, err := backend.saveShare(cmd.Context(), sh, true)
	if err != nil {
		return err
	}
	if opts.wantJSON(cmd) {
		return writeJSONOut(cmd.OutOrStdout(), res)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created share %s (%s) [id=%s revision=%d]\n", res.Share.Name, res.Share.Path, res.Share.ID, res.Share.Revision)
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", w)
	}
	return err
}

func newShareEditCmd(opts *cliClientOpts) *cobra.Command {
	v := &shareFlagValues{}
	cmd := &cobra.Command{
		Use:     "edit <name>",
		Aliases: []string{"set"},
		Short:   "Edit an existing share (only explicitly changed flags are updated)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := applyV1ShareFlags(cmd, v, false); err != nil {
				return err
			}
			backend := opts.backend(cmd)
			sh, err := backend.findShare(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			f := cmd.Flags()
			if f.Changed("path") {
				sh.Path = v.path
			}
			if f.Changed("comment") {
				sh.Comment = v.comment
			}
			if f.Changed("smb") {
				sh.SMB.Enabled = v.smbEnabled
			}
			if f.Changed("browseable") {
				sh.SMB.Browseable = v.browseable
			}
			if f.Changed("access") {
				sh.SMB.Access = v.access
				if (v.access == domain.AccessPublic || v.access == domain.AccessReadOnly) && !f.Changed("users") {
					sh.SMB.Users = nil
				}
			}
			if f.Changed("users") {
				users, err := parseUsersSpec(v.users)
				if err != nil {
					return err
				}
				sh.SMB.Users = users
			}
			if f.Changed("recycle") {
				sh.SMB.RecycleBin = v.recycle
			}
			if f.Changed("recycle-days") {
				sh.SMB.RecycleRetentionDays = v.recycleDays
			}
			if f.Changed("time-machine") {
				sh.SMB.TimeMachine = v.timeMachine
			}
			if f.Changed("time-machine-max-gb") {
				sh.SMB.TimeMachineMaxGB = v.timeMachineMaxGB
			}
			if f.Changed("windows-acls") {
				sh.SMB.WindowsACLs = v.windowsACLs
			}
			if f.Changed("audit") {
				sh.SMB.Audit = v.audit
			}
			if f.Changed("force-user") {
				sh.SMB.ForceUser = v.forceUser
			}
			if f.Changed("force-group") {
				sh.SMB.ForceGroup = v.forceGroup
			}
			if f.Changed("nfs-client") {
				nfsClients, err := parseNFSClients(v.nfsClients)
				if err != nil {
					return err
				}
				sh.NFS.Clients = nfsClients
				if !f.Changed("nfs") {
					sh.NFS.Enabled = len(nfsClients) > 0
				}
			}
			if err := applyV1ExtraFlags(cmd, v, &sh); err != nil {
				return err
			}
			if v.fromJSON != "" {
				whole, err := readShareJSON(cmd, v.fromJSON, sh.Name)
				if err != nil {
					return err
				}
				whole.ID, whole.Name, whole.Revision = sh.ID, sh.Name, sh.Revision
				sh = whole
			}

			if err := sh.Validate(); err != nil {
				return err
			}

			if v.dryRun {
				preview, err := backend.previewShare(cmd.Context(), sh)
				if err != nil {
					return err
				}
				return printSharePreview(cmd.OutOrStdout(), preview, opts.wantJSON(cmd))
			}

			res, err := backend.saveShare(cmd.Context(), sh, false)
			if err != nil {
				return err
			}
			if v.disconnect {
				if err := opts.resolve(cmd).disconnectShare(cmd.Context(), res.Share.Name); err != nil {
					return fmt.Errorf("share saved, but closing its SMB sessions failed: %w", err)
				}
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Updated share %s (%s) [id=%s revision=%d]\n", res.Share.Name, res.Share.Path, res.Share.ID, res.Share.Revision)
			for _, w := range res.Warnings {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", w)
			}
			return err
		},
	}
	bindShareMutationFlags(cmd, v, false)
	return cmd
}

func newShareDeleteCmd(opts *cliClientOpts) *cobra.Command {
	var (
		disconnect bool
		wantID     string
		wantRev    int64
	)
	cmd := &cobra.Command{
		Use:     "delete <name>",
		Aliases: []string{"rm"},
		Short:   "Delete a share (fetches current id and revision automatically)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := opts.backend(cmd)
			sh, err := backend.findShare(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			// --id/--revision pin the version being deleted, as before.
			if cmd.Flags().Changed("id") {
				sh.ID = wantID
			}
			if cmd.Flags().Changed("revision") {
				sh.Revision = wantRev
			}
			res, err := backend.deleteShare(cmd.Context(), sh)
			if err != nil {
				return err
			}
			if disconnect {
				if err := opts.resolve(cmd).disconnectShare(cmd.Context(), sh.Name); err != nil {
					return fmt.Errorf("share deleted, but closing its SMB sessions failed: %w", err)
				}
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Deleted share %s\n", sh.Name)
			for _, w := range res.Warnings {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", w)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&disconnect, "disconnect", false, "Close the share's SMB sessions after deleting it")
	cmd.Flags().StringVar(&wantID, "id", "", "Delete only if the share still has this ID")
	cmd.Flags().Int64Var(&wantRev, "revision", 0, "Delete only if the share is still at this revision")
	return cmd
}

func printSharePreview(w io.Writer, preview sharePreviewResponse, asJSON bool) error {
	if asJSON {
		return writeJSONOut(w, preview)
	}
	_, _ = fmt.Fprintln(w, "# Dry-run preview (no changes applied)")
	if strings.TrimSpace(preview.SMBText) != "" {
		_, _ = fmt.Fprintln(w, "# --- Samba ---")
		_, _ = fmt.Fprint(w, preview.SMBText)
		if !strings.HasSuffix(preview.SMBText, "\n") {
			_, _ = fmt.Fprintln(w)
		}
	}
	if strings.TrimSpace(preview.NFSText) != "" {
		_, _ = fmt.Fprintln(w, "# --- NFS ---")
		_, _ = fmt.Fprint(w, preview.NFSText)
		if !strings.HasSuffix(preview.NFSText, "\n") {
			_, _ = fmt.Fprintln(w)
		}
	}
	return nil
}

func parseUsersSpec(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, raw := range entries {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		user, perm, ok := strings.Cut(item, ":")
		if !ok {
			return nil, fmt.Errorf("invalid --users entry %q: expected <user>:<rw|ro>", item)
		}
		user = strings.TrimSpace(user)
		perm = strings.ToLower(strings.TrimSpace(perm))
		if !domain.UserNameRe.MatchString(user) {
			return nil, fmt.Errorf("invalid share user %q", user)
		}
		if perm != domain.PermRW && perm != domain.PermRO {
			return nil, fmt.Errorf("invalid permission %q for user %q (want rw or ro)", perm, user)
		}
		out[user] = perm
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseNFSClients parses specs of the form <host>[:ro|rw[:root|none|all]].
// IPv6 literals/CIDRs may be bracketed (e.g. [fd00::/8]:ro:root) or unbracketed.
func parseNFSClients(entries []string) ([]domain.NFSClient, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]domain.NFSClient, 0, len(entries))
	for _, raw := range entries {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		cl, err := parseOneNFSClient(item)
		if err != nil {
			return nil, err
		}
		out = append(out, cl)
	}
	return out, nil
}

func parseOneNFSClient(spec string) (domain.NFSClient, error) {
	var host, modeStr, squashStr string
	if strings.HasPrefix(spec, "[") {
		end := strings.Index(spec, "]")
		if end < 0 {
			return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q: missing closing ']'", spec)
		}
		host = spec[1:end]
		rest := spec[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q", spec)
			}
			parts := strings.Split(rest[1:], ":")
			if len(parts) > 2 {
				return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q: expected [host]:ro|rw[:root|none|all]", spec)
			}
			modeStr = parts[0]
			if len(parts) == 2 {
				squashStr = parts[1]
			}
		}
	} else {
		// Split from the right so IPv6 hosts with colons work cleanly, while still
		// validating malformed mode/squash values on IPv4/hostname specs.
		parts := strings.Split(spec, ":")
		switch {
		case len(parts) == 1:
			host = parts[0]
		case len(parts) == 2:
			host = parts[0]
			modeStr = parts[1]
		case len(parts) == 3 && !strings.Contains(spec, "::"):
			host = parts[0]
			modeStr = parts[1]
			squashStr = parts[2]
		default:
			// Likely an unbracketed IPv6 address/CIDR with optional :ro|rw[:squash] suffix.
			last := strings.ToLower(parts[len(parts)-1])
			prev := strings.ToLower(parts[len(parts)-2])
			if isValidSquash(last) && (prev == "ro" || prev == "rw") && len(parts) >= 3 {
				host = strings.Join(parts[:len(parts)-2], ":")
				modeStr = prev
				squashStr = last
			} else if last == "ro" || last == "rw" {
				host = strings.Join(parts[:len(parts)-1], ":")
				modeStr = last
			} else {
				host = spec
			}
		}
	}

	host = strings.TrimSpace(host)
	if err := domain.ValidateNFSHost(host); err != nil {
		return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q: %w", spec, err)
	}

	readOnly := false
	if modeStr != "" {
		switch strings.ToLower(strings.TrimSpace(modeStr)) {
		case "ro":
			readOnly = true
		case "rw":
			readOnly = false
		default:
			return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q: mode must be ro or rw, got %q", spec, modeStr)
		}
	}

	squash := domain.SquashRoot
	if squashStr != "" {
		s := strings.ToLower(strings.TrimSpace(squashStr))
		if !isValidSquash(s) {
			return domain.NFSClient{}, fmt.Errorf("invalid --nfs-client %q: squash must be root, none, or all, got %q", spec, squashStr)
		}
		squash = s
	}

	return domain.NFSClient{
		Host:     host,
		ReadOnly: readOnly,
		Squash:   squash,
	}, nil
}

func isValidSquash(s string) bool {
	return s == domain.SquashRoot || s == domain.SquashNone || s == domain.SquashAll
}

// --- V1 Script Compatibility Commands & Aliases ---

// RegisterV1Aliases is an alias for RegisterCompatCommands.
func RegisterV1Aliases(root *cobra.Command, local ...cliOpener) {
	RegisterCompatCommands(root, local...)
}

// RegisterCompatCommands registers V1-compatible subcommand ergonomics on root:
//   - share / shares (list, create, edit, delete with --dry-run and --json)
//   - snapshot / snapshots (list, create, delete)
//   - backup / backups (list, run, snapshots, ls, restore)
//   - doctor (local agent/samba/nfs/db or API health diagnostics)
//
// If root already contains operational `share` or `snapshot` commands from
// registerOperationalCommands, their existing subcommands are preserved while
// adding the V1 aliases, flags, and API-backed subcommands without collisions.
//
// With a local opener, share create/edit/delete and snapshot create/delete
// work against the local database and host agent by default, like the
// operational commands they sit next to; --url/--token (or DISKYARD_URL /
// DISKYARD_TOKEN) send them to the API instead.
func RegisterCompatCommands(root *cobra.Command, local ...cliOpener) {
	var op *cliOpener
	if len(local) > 0 {
		op = &local[0]
	}
	attachShareCompat(root, op)
	attachSnapshotCompat(root)
	if findSubcommand(root, "backup") == nil {
		root.AddCommand(NewBackupCompatCommand())
	}
	attachBackupRestoreCmds(findSubcommand(root, "backup"), op)
	if findSubcommand(root, "doctor") == nil {
		root.AddCommand(NewDoctorCommand())
	}
}

func attachShareCompat(root *cobra.Command, op *cliOpener) {
	existing := findSubcommand(root, "share")
	if existing == nil {
		root.AddCommand(NewShareCommand())
		return
	}
	ensureAlias(existing, "shares")
	opts := &cliClientOpts{}
	if op != nil {
		opts.local = newLocalTransport(*op)
	}
	bindMissingClientFlags(existing, opts)

	if listCmd := findSubcommand(existing, "list"); listCmd != nil {
		origRunE := listCmd.RunE
		httpList := newShareListCmd(opts)
		listCmd.RunE = func(cmd *cobra.Command, args []string) error {
			if opts.hasExplicitAPI(cmd) || origRunE == nil {
				return httpList.RunE(cmd, args)
			}
			return origRunE(cmd, args)
		}
	} else {
		existing.AddCommand(newShareListCmd(opts))
	}
	if findSubcommand(existing, "create") == nil {
		existing.AddCommand(newShareCreateCmd(opts))
	}
	if findSubcommand(existing, "edit") == nil {
		existing.AddCommand(newShareEditCmd(opts))
	}
	if findSubcommand(existing, "delete") == nil {
		existing.AddCommand(newShareDeleteCmd(opts))
	}
}

func attachSnapshotCompat(root *cobra.Command) {
	existing := findSubcommand(root, "snapshot")
	if existing == nil {
		root.AddCommand(NewSnapshotCompatCommand())
		return
	}
	ensureAlias(existing, "snapshots")
	ensureAlias(existing, "snap")
	opts := &cliClientOpts{}
	bindMissingClientFlags(existing, opts)

	if listCmd := findSubcommand(existing, "list"); listCmd != nil {
		origRunE := listCmd.RunE
		httpList := newSnapshotListCmd(opts)
		listCmd.RunE = func(cmd *cobra.Command, args []string) error {
			if opts.hasExplicitAPI(cmd) || origRunE == nil {
				return httpList.RunE(cmd, args)
			}
			return origRunE(cmd, args)
		}
	} else {
		existing.AddCommand(newSnapshotListCmd(opts))
	}
	if findSubcommand(existing, "create") == nil {
		existing.AddCommand(newSnapshotCreateCmd(opts))
	}
	if findSubcommand(existing, "delete") == nil {
		existing.AddCommand(newSnapshotDeleteCmd(opts))
	}
}

// NewSnapshotCompatCommand returns the V1-compatible `snapshot` command tree
// (`list`, `create`, `delete`).
func NewSnapshotCompatCommand() *cobra.Command {
	opts := &cliClientOpts{}
	cmd := &cobra.Command{
		Use:     "snapshot",
		Aliases: []string{"snapshots", "snap"},
		Short:   "Manage ZFS/Btrfs share snapshots via the Diskyard API",
	}
	bindClientFlags(cmd, opts)
	createCmd := newSnapshotCreateCmd(opts)
	createCmd.Aliases = []string{"take"}
	deleteCmd := newSnapshotDeleteCmd(opts)
	deleteCmd.Aliases = []string{"rm"}
	cmd.AddCommand(newSnapshotListCmd(opts), createCmd, deleteCmd)
	return cmd
}

func newSnapshotListCmd(opts *cliClientOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "list <share>",
		Short: "List ZFS/Btrfs snapshots for a share",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := opts.resolve(cmd)
			var resp struct {
				Snapshots []domain.Snapshot `json:"snapshots"`
			}
			endpoint := "/api/v1/shares/" + url.PathEscape(args[0]) + "/snapshots"
			if err := client.doJSON(cmd.Context(), http.MethodGet, endpoint, nil, &resp); err != nil {
				return err
			}
			if resp.Snapshots == nil {
				resp.Snapshots = []domain.Snapshot{}
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), resp.Snapshots)
			}
			if len(resp.Snapshots) == 0 {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "No snapshots for share %s.\n", args[0])
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "NAME\tBACKEND\tCREATED\tUSED_BYTES")
			for _, sn := range resp.Snapshots {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", sn.Name, sn.Backend, sn.CreatedAt, sn.UsedBytes)
			}
			return tw.Flush()
		},
	}
}

func newSnapshotCreateCmd(opts *cliClientOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "create <share> <name>",
		Short: "Create a ZFS/Btrfs snapshot of a share",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := opts.resolve(cmd)
			var snap domain.Snapshot
			endpoint := "/api/v1/shares/" + url.PathEscape(args[0]) + "/snapshots"
			body := map[string]string{"snapName": args[1]}
			if err := client.doJSON(cmd.Context(), http.MethodPost, endpoint, body, &snap); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), snap)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Created snapshot %s@%s (%s)\n", snap.Share, snap.Name, snap.Backend)
			return err
		},
	}
}

func newSnapshotDeleteCmd(opts *cliClientOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <share> <name>",
		Short: "Delete a ZFS/Btrfs snapshot of a share",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := opts.resolve(cmd)
			var resp map[string]bool
			endpoint := "/api/v1/shares/" + url.PathEscape(args[0]) + "/snapshots/" + url.PathEscape(args[1])
			if err := client.doJSON(cmd.Context(), http.MethodDelete, endpoint, nil, &resp); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), map[string]any{"ok": true, "share": args[0], "name": args[1]})
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Deleted snapshot %s@%s\n", args[0], args[1])
			return err
		},
	}
}

// NewBackupCompatCommand returns the V1-compatible `backup` command (`list`, `run`).
func NewBackupCompatCommand() *cobra.Command {
	opts := &cliClientOpts{}
	cmd := &cobra.Command{
		Use:     "backup",
		Aliases: []string{"backups"},
		Short:   "List, run and restore from backup jobs",
	}
	bindClientFlags(cmd, opts)

	var repo string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List backup jobs (or snapshots inside a --repo)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := opts.resolve(cmd)
			if strings.TrimSpace(repo) != "" {
				var resp struct {
					Snapshots []domain.BackupSnapshot `json:"snapshots"`
				}
				endpoint := "/api/v1/backups/snapshots?repo=" + url.QueryEscape(strings.TrimSpace(repo))
				if err := client.doJSON(cmd.Context(), http.MethodGet, endpoint, nil, &resp); err != nil {
					return err
				}
				if resp.Snapshots == nil {
					resp.Snapshots = []domain.BackupSnapshot{}
				}
				if opts.wantJSON(cmd) {
					return writeJSONOut(cmd.OutOrStdout(), resp.Snapshots)
				}
				if len(resp.Snapshots) == 0 {
					_, err := fmt.Fprintln(cmd.OutOrStdout(), "No backup snapshots found.")
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "ID\tTIME\tPATHS")
				for _, sn := range resp.Snapshots {
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", sn.ID, sn.Time, strings.Join(sn.Paths, ","))
				}
				return tw.Flush()
			}

			var resp struct {
				Jobs []domain.Job `json:"jobs"`
			}
			if err := client.doJSON(cmd.Context(), http.MethodGet, "/api/v1/jobs", nil, &resp); err != nil {
				return err
			}
			backups := make([]domain.Job, 0)
			for _, j := range resp.Jobs {
				if strings.HasPrefix(j.Kind, "backup.") {
					backups = append(backups, j)
				}
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), backups)
			}
			if len(backups) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No backup jobs configured.")
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tNAME\tKIND\tSCHEDULE\tENABLED\tLAST_STATUS")
			for _, j := range backups {
				last := "-"
				if j.LastRun != nil {
					last = j.LastRun.Status
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\n", j.ID, j.Name, j.Kind, j.Schedule, j.Enabled, last)
			}
			return tw.Flush()
		},
	}
	listCmd.Flags().StringVar(&repo, "repo", "", "Optional backup repository URL/path to list snapshots from")

	runCmd := &cobra.Command{
		Use:   "run <job-id-or-name>",
		Short: "Trigger a backup job immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := opts.resolve(cmd)
			var listResp struct {
				Jobs []domain.Job `json:"jobs"`
			}
			if err := client.doJSON(cmd.Context(), http.MethodGet, "/api/v1/jobs", nil, &listResp); err != nil {
				return err
			}
			jobID, err := resolveBackupJobID(listResp.Jobs, args[0])
			if err != nil {
				return err
			}

			var run domain.JobRun
			endpoint := "/api/v1/jobs/" + url.PathEscape(jobID) + "/trigger"
			if err := client.doJSON(cmd.Context(), http.MethodPost, endpoint, nil, &run); err != nil {
				return err
			}
			if opts.wantJSON(cmd) {
				return writeJSONOut(cmd.OutOrStdout(), run)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Triggered backup job %s (run=%s status=%s)\n", run.JobID, run.ID, run.Status)
			return err
		},
	}

	cmd.AddCommand(listCmd, runCmd)
	return cmd
}

// resolveBackupJobID finds the backup job a `backup run` argument names. An
// exact ID wins over a name; only backup.* jobs qualify, so `backup run`
// can never start a scrub, prune or other job, and an unknown argument is an
// error rather than being sent on as a guessed ID.
func resolveBackupJobID(jobs []domain.Job, target string) (string, error) {
	isBackup := func(j domain.Job) bool { return strings.HasPrefix(j.Kind, "backup.") }
	for _, j := range jobs {
		if j.ID == target {
			if !isBackup(j) {
				return "", fmt.Errorf("job %q is a %s job, not a backup job", target, j.Kind)
			}
			return j.ID, nil
		}
	}
	var byName []domain.Job
	other := ""
	for _, j := range jobs {
		if !strings.EqualFold(j.Name, target) {
			continue
		}
		if isBackup(j) {
			byName = append(byName, j)
		} else {
			other = j.Kind
		}
	}
	switch {
	case len(byName) == 1:
		return byName[0].ID, nil
	case len(byName) > 1:
		return "", fmt.Errorf("%d backup jobs are named %q; pass the job id instead", len(byName), target)
	case other != "":
		return "", fmt.Errorf("job %q is a %s job, not a backup job", target, other)
	default:
		return "", fmt.Errorf("no backup job with id or name %q", target)
	}
}

// DoctorCheck represents one diagnostic check reported by `diskyard doctor`.
type DoctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // ok | warn | fail
	Message string `json:"message,omitempty"`
}

// DoctorReport is the JSON and human-readable output of `diskyard doctor`.
type DoctorReport struct {
	Healthy bool          `json:"healthy"`
	Checks  []DoctorCheck `json:"checks"`
}

// NewDoctorCommand returns the `doctor` command checking local agent, Samba, NFS, and DB health.
func NewDoctorCommand() *cobra.Command {
	opts := &cliClientOpts{}
	var localDB, localSocket string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check Diskyard agent, Samba, NFS, and SQLite database health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var report DoctorReport
			if opts.hasExplicitAPI(cmd) {
				report = runDoctorAPI(cmd.Context(), opts.resolve(cmd))
			} else {
				dbPath := localDB
				if dbPath == "" {
					if f := cmd.InheritedFlags().Lookup("db"); f != nil && f.Value.String() != "" {
						dbPath = f.Value.String()
					} else {
						dbPath = "/var/lib/diskyard/diskyard.db"
					}
				}
				sockPath := localSocket
				if sockPath == "" {
					if f := cmd.InheritedFlags().Lookup("agent-socket"); f != nil && f.Value.String() != "" {
						sockPath = f.Value.String()
					} else {
						sockPath = "/run/diskyard/agent.sock"
					}
				}
				report = runDoctorLocal(cmd.Context(), dbPath, sockPath)
			}

			if opts.wantJSON(cmd) {
				if err := writeJSONOut(cmd.OutOrStdout(), report); err != nil {
					return err
				}
			} else {
				for _, ch := range report.Checks {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "[%s] %s: %s\n", strings.ToUpper(ch.Status), ch.Name, ch.Message)
				}
			}
			if !report.Healthy {
				return errors.New("doctor found one or more failing health checks")
			}
			return nil
		},
	}
	bindClientFlags(cmd, opts)
	cmd.Flags().StringVar(&localDB, "doctor-db", "", "Override SQLite DB path for local doctor check")
	cmd.Flags().StringVar(&localSocket, "doctor-socket", "", "Override diskyardd Unix socket path for local doctor check")
	return cmd
}

func runDoctorAPI(ctx context.Context, client *apiClient) DoctorReport {
	report := DoctorReport{Healthy: true}
	var status struct {
		Host       domain.HostStatus `json:"host"`
		ShareCount int               `json:"shareCount"`
		Problems   []string          `json:"problems"`
	}
	if err := client.doJSON(ctx, http.MethodGet, "/api/v1/status", nil, &status); err != nil {
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "api",
			Status:  "fail",
			Message: err.Error(),
		})
		return report
	}
	report.Checks = append(report.Checks, DoctorCheck{
		Name:    "api",
		Status:  "ok",
		Message: fmt.Sprintf("reachable (%s mode, %d shares)", status.Host.Mode, status.ShareCount),
	})
	appendHostStatusChecks(&report, status.Host)
	for _, prob := range status.Problems {
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "storage",
			Status:  "warn",
			Message: prob,
		})
	}
	return report
}

func runDoctorLocal(ctx context.Context, dbPath, sockPath string) DoctorReport {
	report := DoctorReport{Healthy: true}

	// 1. SQLite database check
	var (
		cfg    domain.SystemConfig
		shares []domain.Share
	)
	if _, err := os.Stat(dbPath); err != nil {
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "db",
			Status:  "fail",
			Message: fmt.Sprintf("database unavailable at %s: %v", dbPath, err),
		})
	} else if st, err := store.Open(dbPath, ""); err != nil {
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "db",
			Status:  "fail",
			Message: fmt.Sprintf("failed to open SQLite database %s: %v", dbPath, err),
		})
	} else {
		cfg, _ = st.GetConfig(ctx)
		shares, _ = st.ListShares(ctx)
		_ = st.Close()
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "db",
			Status:  "ok",
			Message: fmt.Sprintf("SQLite OK (%s, %d shares)", dbPath, len(shares)),
		})
	}

	// 2. Privileged agent socket check
	if _, err := os.Stat(sockPath); err != nil {
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "agent",
			Status:  "fail",
			Message: fmt.Sprintf("diskyardd socket missing at %s: %v", sockPath, err),
		})
		appendLocalBinaryChecks(&report)
		return report
	}

	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	hs, err := agent.NewClient(sockPath).Status(checkCtx, cfg, shares)
	if err != nil {
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{
			Name:    "agent",
			Status:  "fail",
			Message: fmt.Sprintf("diskyardd unreachable at %s: %v", sockPath, err),
		})
		appendLocalBinaryChecks(&report)
		return report
	}
	report.Checks = append(report.Checks, DoctorCheck{
		Name:    "agent",
		Status:  "ok",
		Message: fmt.Sprintf("diskyardd responding on %s (%s)", sockPath, hs.Hostname),
	})
	appendHostStatusChecks(&report, hs)
	return report
}

func appendHostStatusChecks(report *DoctorReport, hs domain.HostStatus) {
	// Samba check
	switch {
	case hs.SMB.Active:
		report.Checks = append(report.Checks, DoctorCheck{Name: "samba", Status: "ok", Message: "smbd active"})
	case hs.SMB.Installed:
		report.Checks = append(report.Checks, DoctorCheck{Name: "samba", Status: "warn", Message: nonEmpty(hs.SMB.Message, "smbd installed but not active")})
	default:
		report.Healthy = false
		report.Checks = append(report.Checks, DoctorCheck{Name: "samba", Status: "fail", Message: nonEmpty(hs.SMB.Message, "Samba not installed")})
	}

	// NFS check
	switch {
	case hs.NFS.Active:
		report.Checks = append(report.Checks, DoctorCheck{Name: "nfs", Status: "ok", Message: "nfs-server active"})
	case hs.NFS.Installed:
		report.Checks = append(report.Checks, DoctorCheck{Name: "nfs", Status: "warn", Message: nonEmpty(hs.NFS.Message, "NFS installed but not active")})
	default:
		report.Checks = append(report.Checks, DoctorCheck{Name: "nfs", Status: "warn", Message: nonEmpty(hs.NFS.Message, "NFS server not installed")})
	}

	// Config sync check
	if hs.IncludeActive && hs.InSync {
		report.Checks = append(report.Checks, DoctorCheck{Name: "sync", Status: "ok", Message: "Samba include active and shares in sync"})
	} else {
		msg := "shares or Samba include out of sync"
		if len(hs.Warnings) > 0 {
			msg = strings.Join(hs.Warnings, "; ")
		}
		report.Checks = append(report.Checks, DoctorCheck{Name: "sync", Status: "warn", Message: msg})
	}
}

func appendLocalBinaryChecks(report *DoctorReport) {
	if p, err := exec.LookPath("smbd"); err == nil {
		report.Checks = append(report.Checks, DoctorCheck{Name: "samba", Status: "ok", Message: "smbd found at " + p})
	} else {
		report.Checks = append(report.Checks, DoctorCheck{Name: "samba", Status: "warn", Message: "smbd not found in PATH"})
	}
	if p, err := exec.LookPath("exportfs"); err == nil {
		report.Checks = append(report.Checks, DoctorCheck{Name: "nfs", Status: "ok", Message: "exportfs found at " + p})
	} else {
		report.Checks = append(report.Checks, DoctorCheck{Name: "nfs", Status: "warn", Message: "exportfs not found in PATH"})
	}
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func findSubcommand(parent *cobra.Command, name string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func ensureAlias(cmd *cobra.Command, alias string) {
	for _, a := range cmd.Aliases {
		if a == alias {
			return
		}
	}
	cmd.Aliases = append(cmd.Aliases, alias)
}

func bindMissingClientFlags(cmd *cobra.Command, opts *cliClientOpts) {
	pf := cmd.PersistentFlags()
	if pf.Lookup("url") == nil {
		pf.StringVar(&opts.baseURL, "url", "", "Diskyard API base URL (overrides DISKYARD_URL, default http://127.0.0.1:8480)")
	}
	if pf.Lookup("token") == nil {
		pf.StringVar(&opts.token, "token", "", "Diskyard API bearer token (overrides DISKYARD_TOKEN)")
	}
	if pf.Lookup("json") == nil {
		pf.BoolVar(&opts.asJSON, "json", false, "Output machine-readable JSON")
	}
}
