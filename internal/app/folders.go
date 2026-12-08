package app

import (
	"context"

	"diskyard/internal/system"
)

// Folders lists the sub-directories of path (a share root or inside one),
// or the share roots when path is empty. It only reads.
func (a *App) Folders(ctx context.Context, path string) (system.FolderList, error) {
	v, err := a.Sys.ListFolders(ctx, path)
	if err != nil {
		return system.FolderList{}, hostError(err)
	}
	return v, nil
}

// folderDefaults fills in the group and mode a client left out.
func folderDefaults(group, mode string) (string, string) {
	if group == "" {
		group = system.DefaultFolderGroup
	}
	if mode == "" {
		mode = system.DefaultFolderMode
	}
	return group, mode
}

// CreateFolder makes one new plain folder for a share, owned by root with
// group and mode ("" for users and 2775). It is logged as folder.create.
// CreateFolderAs makes one as a dataset or subvolume.
func (a *App) CreateFolder(ctx context.Context, path, group, mode string) error {
	return a.CreateFolderAs(ctx, NewFolder{Path: path, Group: group, Mode: mode})
}

// SetFolderPermissions sets the group and mode of one existing folder ("" for
// users and 2775), never recursively. It is logged as folder.permissions.
func (a *App) SetFolderPermissions(ctx context.Context, path, group, mode string) error {
	group, mode = folderDefaults(group, mode)
	_, err := a.change(ctx, "folder.permissions", path, false, func(ctx context.Context) (Result, error) {
		if err := a.Sys.SetFolderPermissions(ctx, path, group, mode); err != nil {
			return Result{}, hostError(err)
		}
		return Result{}, nil
	})
	return err
}
