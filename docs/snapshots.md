# Datasets, limits and snapshots

A share's folder can be a ZFS dataset or a Btrfs subvolume of its own. That
gives the share a size limit and snapshots, which Windows shows as Previous
Versions.

## A folder of its own, with a limit

A new folder can be made as a ZFS dataset (inside a dataset's own folder) or
a Btrfs subvolume, from the page, `diskyard folder add PATH --as dataset
--limit 500G`, or MCP. A dataset's limit is its `refquota`: it caps the
share's own files, and snapshots do not count against it. A subvolume can
have a limit only when Btrfs quotas are already on; diskyard never turns
them on. An existing folder is never converted, and deleting a share never
deletes its dataset or subvolume.

## Snapshots

Snapshots are scheduled per share in the config and run by
`diskyard-snapshot@.service`:

    "snapshots": [
      { "share": "media", "keep": { "hourly": 24, "daily": 7, "weekly": 4, "monthly": 6 },
        "at": "00:00", "weekday": "sun", "day_of_month": 1 }
    ]

diskyard names its snapshots `diskyard-<period>_<UTC time>` and only ever
deletes its own; snapshots taken by hand (`diskyard snapshot take SHARE`)
are kept until deleted by hand, and other tools' snapshots are shown but
never touched. On Btrfs the snapshots are read-only subvolumes in
`.snapshots` inside the share's folder. Turn on Previous Versions
(`--previous-versions`) to see them in Windows, and "let NFS clients browse
snapshots" (`--nfs-snapshots`) to reach them under an NFS mount in
`.zfs/snapshot` (the export gets `crossmnt`); on Btrfs, NFS clients see
`.snapshots` either way. Snapshots are read-only to every client.


[Back to the README](../README.md)
