package storage

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The block device tree: what is on each disk (partitions, arrays, LVM,
// filesystems), so a pool's member can be traced to the whole disk under it,
// and a disk that holds nothing can be offered as a replacement. It comes
// from the same lsblk call that lists the disks, without --nodeps, and from
// udev's database (/run/udev/data/b<major>:<minor>) for the disks'
// /dev/disk/by-id names. Neither opens a disk: lsblk reads /sys and udev's
// database, udev's database is a file.

// lsblkTreeArgs lists every block device, sizes in bytes, without --nodeps
// (so partitions, md arrays and device-mapper devices are listed under their
// disks) and with the columns the tree needs. The health reader runs the
// same: it reads LVM too, which needs the tree.
var lsblkTreeArgs = []string{"--json", "--bytes", "-o", "NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN,FSTYPE,UUID,MOUNTPOINT,MAJ:MIN,PTTYPE"}

// udevDataDir is where udev keeps what it knows of each device.
const udevDataDir = "/run/udev/data/"

// byIDRe is the only shape of /dev/disk/by-id path taken from udev's
// database. It holds nothing a shell expands, so a command shown with one
// can be pasted as it is.
var byIDRe = regexp.MustCompile(`^/dev/disk/by-id/[A-Za-z0-9][A-Za-z0-9._:+-]{0,200}$`)

// majMinRe is a device number as lsblk prints it.
var majMinRe = regexp.MustCompile(`^[0-9]{1,6}:[0-9]{1,9}$`)

// blockNode is one block device in the tree.
type blockNode struct {
	name, path, typ, fstype, uuid, mountpoint, majmin string
	ptType                                            string // "gpt", "dos", ""
	size                                              *int64
	parents                                           []string // names
	children                                          []string // names
	byID                                              []string // /dev/disk/by-id/... links
}

// blockTree is every block device lsblk listed, by kernel name.
type blockTree struct {
	nodes map[string]*blockNode
	// links maps a /dev path that names a device (its own path, a
	// /dev/disk/by-id link, a /dev/mapper name) to the device's name.
	links map[string]string
}

// parseLsblkTree reads the same JSON as parseLsblk, every level of it.
// Devices with more than one parent (an md array over two partitions) are
// listed under each; they are one node with several parents.
func parseLsblkTree(s string) *blockTree {
	t := &blockTree{nodes: map[string]*blockNode{}, links: map[string]string{}}
	var doc struct {
		Blockdevices []json.RawMessage `json:"blockdevices"`
	}
	if json.Unmarshal([]byte(s), &doc) != nil {
		return t
	}
	var walk func(raw json.RawMessage, parent string, depth int)
	walk = func(raw json.RawMessage, parent string, depth int) {
		if depth > 16 || len(t.nodes) >= 16*maxItems {
			return
		}
		var dev map[string]json.RawMessage
		if json.Unmarshal(raw, &dev) != nil || dev == nil {
			return
		}
		name := jsonString(dev["name"])
		if name == "" {
			return
		}
		n := t.nodes[name]
		if n == nil {
			n = &blockNode{name: name, path: jsonString(dev["path"]), typ: jsonString(dev["type"]), fstype: jsonString(dev["fstype"]),
				uuid: jsonString(dev["uuid"]), mountpoint: jsonString(dev["mountpoint"]), majmin: jsonString(dev["maj:min"]), size: jsonInt(dev["size"])}
			if pt := jsonString(dev["pttype"]); pt == "gpt" || pt == "dos" {
				n.ptType = pt
			}
			if n.path == "" {
				n.path = "/dev/" + name
			}
			t.nodes[name] = n
			t.links[n.path] = name
		}
		if parent != "" && !contains(n.parents, parent) {
			n.parents = append(n.parents, parent)
			if p := t.nodes[parent]; p != nil && !contains(p.children, name) {
				p.children = append(p.children, name)
			}
		}
		var kids []json.RawMessage
		if json.Unmarshal(dev["children"], &kids) == nil {
			for _, k := range kids {
				walk(k, name, depth+1)
			}
		}
	}
	for _, raw := range doc.Blockdevices {
		walk(raw, "", 0)
	}
	return t
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// readUdevLinks reads each device's /dev/disk/by-id links from udev's
// database: its "S:" lines name the device's links relative to /dev. A
// device udev has no record of has none; a link of any other shape is
// skipped.
func (t *blockTree) readUdevLinks(fsys FS) {
	names := make([]string, 0, len(t.nodes))
	for name := range t.nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		n := t.nodes[name]
		if !majMinRe.MatchString(n.majmin) {
			continue
		}
		data, err := fsys.ReadFile(udevDataDir + "b" + n.majmin)
		if err != nil {
			continue
		}
		s, _ := clip(string(data))
		for _, l := range lines(s) {
			link, ok := strings.CutPrefix(l, "S:")
			if !ok || !strings.HasPrefix(link, "disk/by-id/") {
				continue
			}
			p := "/dev/" + link
			if !byIDRe.MatchString(p) || len(n.byID) >= 32 {
				continue
			}
			n.byID = append(n.byID, p)
			t.links[p] = name
		}
	}
}

// byIDRank orders a disk's by-id names: the ones that carry the model and
// serial a person can read off the label first (ata-, nvme- by model, scsi-,
// usb-), then the world wide name, then the rest. The OpenZFS FAQ
// ("Selecting /dev/ names when creating a pool") recommends by-id names.
func byIDRank(p string) int {
	base := strings.TrimPrefix(p, "/dev/disk/by-id/")
	switch {
	case strings.Contains(base, "-part"):
		return 99
	case strings.HasPrefix(base, "ata-"), strings.HasPrefix(base, "nvme-") && !strings.HasPrefix(base, "nvme-eui.") && !strings.HasPrefix(base, "nvme-nvme."):
		return 0
	case strings.HasPrefix(base, "scsi-") && !strings.HasPrefix(base, "scsi-0") && !strings.HasPrefix(base, "scsi-1"):
		return 1
	case strings.HasPrefix(base, "usb-"):
		return 2
	case strings.HasPrefix(base, "wwn-"):
		return 3
	}
	return 4
}

// bestByID is the by-id name to show for a device, "" when it has none.
func bestByID(links []string) string {
	best, rank := "", 100
	for _, l := range links {
		if r := byIDRank(l); r < rank || (r == rank && l < best) {
			best, rank = l, r
		}
	}
	if rank == 99 {
		return ""
	}
	return best
}

// lookup finds a device by a name a tool printed: a kernel name ("sdb1"), a
// /dev path, a /dev/disk/by-id link or its last part ("ata-..."), or a
// /dev/mapper name.
func (t *blockTree) lookup(name string) *blockNode {
	if t == nil || name == "" {
		return nil
	}
	if n := t.nodes[name]; n != nil {
		return n
	}
	for _, p := range []string{name, "/dev/" + name, "/dev/disk/by-id/" + name, "/dev/mapper/" + name} {
		if k, ok := t.links[p]; ok {
			return t.nodes[k]
		}
	}
	if k, ok := strings.CutPrefix(name, "/dev/"); ok {
		return t.nodes[k]
	}
	return nil
}

// disksUnder lists the whole disks a device is on, in name order: itself
// when it is a disk, else every disk its parents lead to.
func (t *blockTree) disksUnder(n *blockNode) []string {
	if n == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	var up func(n *blockNode, depth int)
	up = func(n *blockNode, depth int) {
		if n == nil || depth > 16 || seen[n.name] {
			return
		}
		seen[n.name] = true
		if len(n.parents) == 0 {
			if n.typ == "disk" {
				out = append(out, n.name)
			}
			return
		}
		for _, p := range n.parents {
			up(t.nodes[p], depth+1)
		}
	}
	up(n, 0)
	sort.Strings(out)
	return out
}

// memberDisk is the whole disk a pool member is on, "" when it is on none
// or on more than one (a member that is itself an array).
func (t *blockTree) memberDisk(name string) string {
	ds := t.disksUnder(t.lookup(name))
	if len(ds) == 1 {
		return ds[0]
	}
	return ""
}

// holds says what is on a disk that is in no pool, "" when nothing is: its
// partitions, a filesystem or other signature, what is mounted.
func (t *blockTree) holds(name string) string {
	n := t.nodes[name]
	if n == nil {
		return ""
	}
	var what []string
	if n.fstype != "" {
		s := fmt.Sprintf("a %s signature", n.fstype)
		if n.mountpoint != "" {
			s += ", mounted at " + n.mountpoint
		}
		what = append(what, s)
	} else if n.mountpoint != "" {
		what = append(what, "a filesystem mounted at "+n.mountpoint)
	}
	if len(n.children) > 0 {
		kids := append([]string{}, n.children...)
		sort.Strings(kids)
		parts := true
		var names []string
		for i, k := range kids {
			c := t.nodes[k]
			if c != nil && c.typ != "part" {
				parts = false
			}
			if i == 4 {
				names = append(names, fmt.Sprintf("%d more", len(kids)-4))
				continue
			} else if i > 4 {
				continue
			}
			if c != nil && c.mountpoint != "" {
				k += " (mounted at " + c.mountpoint + ")"
			}
			names = append(names, k)
		}
		noun := plural(len(kids), "device", "devices")
		if parts {
			noun = plural(len(kids), "partition", "partitions")
		}
		what = append(what, noun+" "+listText(names))
	}
	return listText(what)
}
