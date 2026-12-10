// The shapes the API sends and accepts; see DESIGN.md.

export type Perm = 'rw' | 'ro';
export type Access = 'public' | 'secure' | 'private';
export type Squash = 'root' | 'none' | 'all';

export interface SMB {
  enabled: boolean;
  browseable: boolean;
  access: Access;
  users: Record<string, Perm> | null;
  forceUser: string;
  forceGroup: string;
  createMask: string;
  directoryMask: string;
  // Absent on a server from before these existed.
  recycleBin?: boolean;
  windowsAcls?: boolean;
  audit?: boolean;
  // Other Samba settings, from the list the server allows (GET smb/options).
  extra?: Record<string, string> | null;
  // Snapshots of the share's folder shown to SMB clients as earlier versions.
  previousVersions?: boolean;
  previousVersionsFrom?: string;
  // Macs may back up here with Time Machine (a beta), using at most this many GB; 0 is no limit.
  timeMachine?: boolean;
  timeMachineMaxGB?: number;
}

// GET smb/timemachine: whether this server tells Macs about its Time Machine shares.
export interface TimeMachineStatus {
  shares: string[];
  state: 'advertised' | 'restart' | 'probably' | 'blocked';
  sambaAvahi: string;
  avahi: string;
  announced: string[] | null;
  problems: string[] | null;
  message: string;
  byHand: string;
  beta: string;
}

export interface SmbOption {
  name: string;
  kind: 'boolean' | 'enum' | 'integer' | 'mode' | 'hosts' | 'patterns' | 'users';
  values: string[] | null;
  min: number | null;
  max: number | null;
  default: string;
  description: string;
  group: 'files' | 'access' | 'permissions' | 'performance' | string;
}

export interface NFSClient {
  host: string;
  readOnly: boolean;
  squash: Squash;
  anonUid: number | null;
  anonGid: number | null;
  async: boolean;
}

export interface NFS {
  enabled: boolean;
  clients: NFSClient[] | null;
  fsid: number;
  // Lets NFS clients walk into the snapshots of the share's folder.
  browseSnapshots?: boolean;
  snapshotsFrom?: string;
}

export interface Share {
  name: string;
  path: string;
  comment: string;
  smb: SMB;
  nfs: NFS;
}

export interface User {
  name: string;
  uid: number;
  managed: boolean;
  unsupported?: boolean;
  // The person this share user belongs to, when someone who signs in with
  // single sign-on owns it. signedIn is false for a link an admin made that
  // the person has not taken yet.
  person?: { email: string; signedIn: boolean; lastSeen?: string };
}

// GET /api/me/share-account: the share user of the person signed in.
export interface ShareAccount {
  user: string;
  // Without a user: the name a new account would get, and why none can be made.
  suggested: string;
  blocked: string;
  // What to type before a share's name: \\host\share.
  host: string;
  shares: { name: string; comment: string; access: 'read' | 'write' }[] | null;
}

export interface ServiceStatus {
  installed: boolean;
  active: 'active' | 'inactive' | 'failed' | 'unknown';
  unit: string;
  // What systemd says about starting at boot, and whether diskyard can start it.
  enabled?: string;
  canStart?: boolean;
}

export interface Status {
  samba: ServiceStatus;
  nfs: ServiceStatus;
  includePresent: boolean;
  includeError?: string;
  includeLine: string;
  inSync: boolean;
  drift: string[];
  // Shares that a hand-written file still defines as well.
  duplicates?: { share: string; protocol: 'smb' | 'nfs'; file: string; lines: string; what: string }[] | null;
  // Hand-written NFS exports the NFS server complains about. They do not stop a save.
  exportsProblems?: { file: string; line: number; problem: string; message: string }[] | null;
}

// ---- what a share's folder is, its size limit and its snapshots ----

export interface SnapshotRun {
  trigger: 'schedule' | 'catch-up' | string;
  unit: string;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'warning' | 'failed' | string;
  result: string;
  snapshot: string;
  period: string;
  removed: string[] | null;
  durationSeconds: number;
}

export interface SnapshotSchedule {
  keep: { frequent: number; hourly: number; daily: number; weekly: number; monthly: number };
  at: string;
  weekday: string;
  dayOfMonth: number;
  text: string;
}

export interface Volume {
  share: string;
  path: string;
  kind: 'directory' | 'dataset' | 'subvolume';
  filesystem: string;
  dataset: string;
  subvolumeId: number;
  // The storage pool the folder is on; null when none, absent on an older server.
  pool?: PoolRef | null;
  usedBytes: number | null;
  limitBytes: number | null;
  snapshotsBytes: number | null;
  canSetLimit: boolean;
  limitReason: string;
  snapshots: {
    canSnapshot: boolean;
    reason: string;
    count: number;
    diskyard: number;
    newest: string | null;
    schedule: SnapshotSchedule | null;
    // Where the schedule is set: the config file, this page, or nowhere.
    scheduleSource?: 'config' | 'page' | '';
    nextRun: string | null;
    lastRun: SnapshotRun | null;
    running: boolean;
    startError: string;
    listError: string;
  };
  snapshotDir: string;
  previousVersions: { enabled: boolean; canEnable: boolean; reason: string; where: string };
  nfsSnapshots: { enabled: boolean; canEnable: boolean; reason: string; path: string; listed: boolean; alwaysVisible: boolean; where: string };
  error: string;
}

export interface Snapshot {
  name: string;
  created: string;
  origin: 'scheduled' | 'manual' | 'other';
  period: string;
  usedBytes: number | null;
  referencedBytes: number | null;
  canDelete: boolean;
  keptAs: string;
}

export interface SnapshotList {
  share: string;
  volume: Volume;
  snapshots: Snapshot[] | null;
  checkedAt: string;
}

// One folder of a snapshot (GET shares/NAME/snapshots/SNAP/files?path=).
export interface SnapshotEntry {
  name: string;
  kind: 'folder' | 'file' | 'link' | 'other';
  sizeBytes: number | null;
  modified: string | null;
  target?: string;
  canRestore: boolean;
}

// A share's latest restore from a snapshot (GET shares/NAME/restore).
export interface RestoreRecord {
  share: string;
  snapshot: string;
  taken: string | null;
  path: string;
  kind: string;
  into: string;
  name: string;
  bytes: number | null;
  by: string;
  unit: string;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'failed';
  result: string;
}

export interface SnapshotFiles {
  share: string;
  snapshot: string;
  taken: string | null;
  path: string;
  entries: SnapshotEntry[] | null;
  total: number;
  more: boolean;
  restore: RestoreRecord | null;
}

// How a folder that does not exist yet could be made (GET folders/options).
export interface FolderOption {
  kind: 'directory' | 'dataset' | 'subvolume';
  available: boolean;
  reason: string;
  dataset: string;
  canLimit: boolean;
  limitReason: string;
}

// ---- shares found in hand-written files (GET /api/import) ----

export interface Removal { protocol: 'smb' | 'nfs'; file: string; lines: string; what: string }

export interface ImportItem {
  name: string;
  status: 'ready' | 'partial' | 'blocked';
  samba: { file: string; lines: string; section?: string }[] | null;
  nfs: { file: string; lines: string } | null;
  share: Share;
  dropped: string[] | null;
  problems: string[] | null;
  notes: string[] | null;
  addRoot: string;
  usersWithoutPassword: string[] | null;
  removeFrom: Removal[] | null;
}

export interface ImportView {
  revision: number;
  items: ImportItem[] | null;
  skipped: { name: string; file: string; lines: string; reason: string }[] | null;
  errors: string[] | null;
}

export interface ImportResult {
  revision: number;
  warnings: string[] | null;
  imported: { name: string; removeFrom: Removal[] | null }[];
  next: string;
}

export interface GeneratedFile {
  path: string;
  content: string;
}

export interface View {
  revision: number;
  shares: Share[];
  users: User[] | null;
  usersError: string;
  status: Status;
  shareRoots: string[];
  rendered: { samba: GeneratedFile; nfs: GeneratedFile };
}

export interface Session {
  authenticated: boolean;
  setupNeeded?: boolean;
  // Which ways of signing in the server offers. Absent on an older server: password only.
  methods?: { password: boolean; oidc: boolean; oidcName: string };
  version?: string;
  // Set by `diskyard demo`: a fake server with sample data that anyone may open.
  demo?: boolean;
  // How often the demo puts its sample data back, in minutes. 0 or absent: never.
  demoResetMinutes?: number;
  // "viewer" may look but not change anything; "member" sees only their own
  // share account. Absent on an older server: admin.
  role?: 'admin' | 'viewer' | 'member';
  // Signed in with single sign-on, so they can have a share account of their own.
  person?: boolean;
  features?: Record<string, boolean>;
}

export interface ChangeResult {
  revision: number;
  warnings: string[] | null;
  // Present when the change asked for connected people to be cut off.
  disconnect?: { share: string; sessions: number; users: string[] | null; closed: number; error: string; nfs: string; message: string };
}

// ---- storage status (GET /api/storage) ----

export interface DiskHealth {
  status: 'ok' | 'failing' | 'unknown' | 'asleep' | 'unsupported';
  temperatureC: number | null;
  powerOnHours: number | null;
  reallocatedSectors: number | null;
  pendingSectors: number | null;
  percentageUsed: number | null;
  mediaErrors: number | null;
  error: string;
  // Why there is no health report, when the server knows.
  note?: string;
}

export interface Disk {
  name: string;
  path: string;
  sizeBytes: number | null;
  model: string;
  serial: string;
  rotational: boolean | null;
  transport: string;
  health: DiskHealth | null;
  // Absent on an older server.
  byId?: string;
  partTable?: string;
  // The pools the disk, or something on it, is in.
  pools?: PoolRef[];
  // What is on a disk that is in no pool; "" when nothing lsblk shows.
  holds?: string;
}

export interface PoolRef {
  kind: string;
  name: string;
}

export interface PoolMember {
  name: string;
  path: string;
  role: string;
  state: string;
  readErrors: number | null;
  writeErrors: number | null;
  checksumErrors: number | null;
  // The whole disk the member is on; "" when none is known.
  disk?: string;
  group?: string;
  devid?: number;
  flushErrors?: number | null;
  generationErrors?: number | null;
}

export interface LogicalVolume {
  name: string;
  sizeBytes: number | null;
  layout: string;
  state: string;
  active: boolean;
  health: string;
  mountpoint: string;
  pool: string;
  syncPercent: number | null;
  dataPercent: number | null;
  metadataPercent: number | null;
}

export interface PoolCheck {
  kind: string;
  finishedAt: string | null;
  errors: number | null;
  inProgress: boolean;
  percentDone: number | null;
}

export interface Pool {
  name: string;
  kind: 'zfs' | 'mdadm' | 'snapraid' | 'mergerfs' | 'btrfs' | 'lvm';
  state: 'healthy' | 'degraded' | 'failed' | 'unknown';
  summary: string;
  sizeBytes: number | null;
  usedBytes: number | null;
  freeBytes: number | null;
  members: PoolMember[];
  lastCheck: PoolCheck | null;
  mountpoint: string;
  uuid?: string;
  // A Btrfs filesystem's profiles ("raid1").
  profile?: string;
  // A ZFS pool's vdev kind or an mdadm array's level.
  layout?: string;
  // An LVM volume group's logical volumes.
  volumes?: LogicalVolume[];
  // Which disk guidance the page offers; absent on an older server.
  guidance?: { replace: string[]; add: boolean };
  // Routine operations (scrub, check, sync); absent on an older server.
  operations?: PoolOperation[];
  running?: PoolRunning | null;
  maintenanceError?: string;
}

export interface PoolRecord {
  operation: string;
  trigger: 'schedule' | 'catch-up' | 'manual' | string;
  by: string;
  force: boolean;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'errors' | 'failed' | 'refused' | 'stopped' | string;
  step: string;
  percent: number | null;
  result: string;
  durationSeconds: number;
}

export interface PoolOperation {
  name: 'scrub' | 'check' | 'sync' | string;
  label: string;
  canStart: boolean;
  reason: string;
  schedule: JobSchedule | null;
  nextRun: string | null;
  lastRun: PoolRecord | null;
  startError: string;
}

export interface PoolRunning {
  operation: string;
  started: string;
  percent: number | null;
  step: string;
  trigger: string;
  by: string;
  canStop: boolean;
  stopReason: string;
}

export interface StorageReport {
  // null when the disks could not be listed at all; [] when there are none.
  disks: Disk[] | null;
  pools: Pool[];
  problems: string[];
  sources: { name: string; available: boolean; error: string; note?: string }[];
  checkedAt?: string;
}

// ---- disk guidance (GET /api/storage/guide) ----

export interface GuideCandidate {
  name: string;
  path: string;
  byId: string;
  sizeBytes: number | null;
  model: string;
  serial: string;
  offered: boolean;
  reason: string;
}

export interface GuideStep {
  text: string;
  command?: string;
  file?: string;
  line?: string;
  warning?: string;
  optional?: boolean;
}

export interface Guide {
  action: 'replace' | 'add';
  pool: PoolRef;
  member?: string;
  disks: string[];
  supported: boolean;
  summary: string;
  steps: GuideStep[];
  docs: string[];
}

export interface GuideView {
  candidates: GuideCandidate[];
  guide: Guide | null;
}

// ---- audit log (GET /api/audit) ----

export interface AuditEntry {
  time: string;
  actor: string;
  via: string;
  action: string;
  target: string;
  outcome: string;
  revision?: number;
  detail?: string; // before and after, in words, for some changes
}

// ---- backup status (GET /api/backups) ----

export interface BackupStatus {
  name: string;
  kind: 'restic' | 'borg' | 'pbs' | 'kopia';
  repository: string;
  state: 'ok' | 'stale' | 'failed' | 'never' | 'unknown';
  summary: string;
  lastSnapshot: { id: string; time: string; host: string; paths: string[] | null; sizeBytes: number | null } | null;
  snapshotCount: number;
  maxAgeHours: number;
  coverageKnown: boolean;
  checkedAt: string | null;
  error: string;
  job?: BackupJob | null;
  // Where it is set: the config file or this page.
  source?: 'config' | 'page';
}

// ---- getting files back from a restic backup ----

export interface ResticSnapshot {
  id: string;
  shortId: string;
  time: string;
  host: string;
  paths: string[];
  tags: string[];
}

// What restic last said while restoring.
export interface RestoreProgress {
  percent: number;
  filesDone: number;
  filesTotal: number;
  bytesDone: number;
  bytesTotal: number;
  secondsLeft: number;
  errors: number;
}

// A backup's latest restore (GET backups/NAME/restore).
export interface BackupRestoreRecord {
  backup: string;
  snapshot: string;
  shortId: string;
  taken: string | null;
  path: string;
  kind: string;
  to: string;
  share: string;
  name: string;
  bytes: number | null;
  progress: RestoreProgress | null;
  by: string;
  unit: string;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'failed';
  result: string;
}

export interface BackupSnapshots {
  backup: string;
  snapshots: ResticSnapshot[] | null;
  restore: BackupRestoreRecord | null;
}

// One folder of a backup's snapshot (GET backups/NAME/snapshots/ID/files?path=).
export interface BackupFiles {
  backup: string;
  snapshot: string;
  shortId: string;
  taken: string | null;
  path: string;
  entries: SnapshotEntry[] | null;
  total: number;
  more: boolean;
  original: { path: string; share: string } | null;
  restore: BackupRestoreRecord | null;
}

// One run of a backup job, or one verification.
export interface JobRecord {
  kind: 'backup' | 'verify';
  trigger: 'schedule' | 'manual' | 'catch-up' | string;
  started: string;
  finished: string | null;
  state: 'running' | 'ok' | 'warning' | 'failed';
  step: string;
  error: string;
  durationSeconds: number;
  snapshotId: string;
  summary: { filesNew: number; filesChanged: number; filesUnmodified: number; dataAdded: number; totalFilesProcessed: number; totalBytesProcessed: number } | null;
  pruned: boolean;
  sampledFile: string;
  heartbeatError: string;
}

export interface JobSchedule { at: string; days: string[] | null; dayOfMonth: number; text: string }

export interface BackupJob {
  schedule: JobSchedule;
  nextRun: string | null;
  nextRuns?: string[] | null;
  running: boolean;
  runningKind: string;
  step: string;
  lastRun: JobRecord | null;
  lastVerify: JobRecord | null;
  verifySchedule: JobSchedule | null;
  nextVerify: string | null;
  sources: { kind: 'path' | 'lvm' | 'pull' | string; label: string; requireContent: boolean }[] | null;
  retention: { keepLast: number; keepDaily: number; keepWeekly: number; keepMonthly: number; keepYearly: number; pruneOn: string; maxUnused: string } | null;
  heartbeat: { kind: string; verify: boolean } | null;
  startError: string;
  error: string;
}

// ---- backups set on the page (GET /api/settings/backups, admin only) ----

export interface ScheduleInput { at: string; days: string[]; dayOfMonth: number }

export interface BackupJobInput {
  schedule: ScheduleInput;
  host: string;
  tags: string[];
  sources: { path: string; requireContent: boolean }[];
  excludes: string[];
  limitUploadKiB: number;
  retention: { keepLast: number; keepDaily: number; keepWeekly: number; keepMonthly: number; keepYearly: number; pruneOn: string; maxUnused: string } | null;
  verify: { schedule: ScheduleInput; readDataSubset: string; restoreSample: boolean; sampleUnder: string[] } | null;
  heartbeat: { kind: string; endpoint: string; verifyEndpoint: string } | null;
}

// A backup as the page edits it. secrets says which are set, never their values.
export interface BackupSetting {
  name: string;
  kind: 'restic' | 'borg' | 'pbs' | 'kopia';
  repository: string;
  maxAgeHours: number;
  namespace: string;
  host: string;
  backupId: string;
  secrets: Record<string, boolean>;
  job: BackupJobInput | null;
  shadowed: boolean;
}

export interface BackupSettings {
  backups: BackupSetting[] | null;
  configNames: string[] | null;
  shareRoots: string[] | null;
  max: number;
}

export interface BackupTest { ok: boolean; state: string; summary: string; error: string }

export interface BackupsView {
  backups: BackupStatus[] | null;
  checking: boolean;
  problems: { key: string; message: string }[] | null;
  shares: { name: string; path: string; backups: string[] | null; coverageKnown: boolean }[] | null;
}

// ---- cloud mirrors (GET /api/mirrors; settings admin only) ----

export interface MirrorCounts { new: number; updated: number; deleted: number; deletesRefused: number; bytes: number; errors: number }

export interface MirrorProgress {
  bytes: number; totalBytes: number; transfers: number; totalTransfers: number; checks: number; totalChecks: number;
  deletes: number; speedBytes: number; etaSeconds: number | null; percent: number | null;
}

// One run or check of a mirror.
export interface MirrorRecord {
  kind: 'run' | 'check';
  trigger: 'schedule' | 'manual' | 'catch-up' | string;
  by: string;
  unit: string;
  mode: 'copy' | 'mirror';
  source: string;
  destination: string;
  maxDelete: number;
  allowDeletes: number;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'failed' | 'refused' | 'stopped';
  step: string;
  result: string;
  error: string;
  durationSeconds: number;
  progress: MirrorProgress | null;
  counts: MirrorCounts | null;
  items: { action: 'copy' | 'update' | 'delete' | string; name: string; size: number }[] | null;
  moreItems: number;
  fingerprint: string;
  heartbeatError: string;
}

export interface MirrorView {
  name: string;
  origin: 'config' | 'page';
  mode: 'copy' | 'mirror';
  folder: string;
  destination: string;
  remote: string;
  schedule: JobSchedule;
  nextRun: string | null;
  maxDelete: number | null;
  limitUploadKiB: number;
  excludes: string[] | null;
  heartbeat: { kind: string } | null;
  running: boolean;
  runningKind: '' | 'run' | 'check';
  lastRun: MirrorRecord | null;
  lastCheck: MirrorRecord | null;
  checkCurrent: boolean;
  lastOk: string | null;
  stale: boolean;
  startError: string;
  error: string;
}

export interface PageRemote { name: string; kind: 'b2' | 's3'; provider: string; endpoint: string; region: string; usedBy: string[] | null }

export interface MirrorsView {
  mirrors: MirrorView[] | null;
  rclone: { installed: boolean; version: string; minVersion: string; remotes: string[] | null; checkedAt: string | null; error: string };
  pageRemotes: PageRemote[] | null;
  shadowed: string[] | null;
  problems: { key: string; message: string }[] | null;
  error: string;
}

export interface MirrorInput {
  name: string;
  folder: string;
  destination: string;
  mode: 'copy' | 'mirror';
  schedule: ScheduleInput;
  maxDelete: number | null;
  limitUploadKiB: number;
  excludes: string[];
}

export interface RemoteSetting { name: string; kind: 'b2' | 's3'; provider: string; endpoint: string; region: string; keys: Record<string, boolean> }

export interface MirrorSettings {
  mirrors: (MirrorInput & { shadowed: boolean })[] | null;
  remotes: RemoteSetting[] | null;
  configNames: string[] | null;
  shareRoots: string[] | null;
  s3Providers: string[] | null;
  defaultMaxDelete: number;
}

// ---- connected clients (GET /api/clients) ----

export interface ClientsReport {
  smb: { user: string; address: string; clientName: string; protocol: string; encrypted: boolean; signed: boolean; shares: { name: string; since: string }[]; openFiles: number }[];
  nfs: { address: string; name: string; minorVersion: number | null; state: string }[];
  sources: { name: string; available: boolean; error: string }[];
  notes: string[];
}

// ---- alerts (GET /api/alerts) ----

export interface AlertsView {
  configured: boolean;
  // Where the destinations are set: the config file, the page, or nowhere.
  source?: 'config' | 'page' | '';
  destinations: { name: string; kind: string; to?: string[] }[];
  current: { key: string; text: string; since: string | null; announced: boolean }[];
  pending: number;
  lastError: string;
  lastCheck: string | null;
  // How many browsers get notifications; absent on an older server.
  pushSubscriptions?: number;
}

// ---- where alerts go, set on the page (GET /api/settings/alerts, admin only) ----

// Which secrets are set; their values never leave the server.
export type SecretsSet = Partial<Record<'url' | 'token' | 'user' | 'password', boolean>>;

export interface DestinationSetting {
  id: string; // "webhook:<name>" or "email"
  name: string;
  kind: string;
  chatId?: string;
  key?: string;
  tag?: string;
  host?: string;
  port?: number;
  from?: string;
  to?: string[];
  username?: string;
  tls?: string;
  secrets: SecretsSet;
}

export interface HeartbeatSetting {
  source: 'config' | 'page';
  readOnly: boolean;
  set: boolean;
  kind?: string;
  endpoint?: string;
  intervalMinutes?: number;
  failOnDegraded: boolean;
  secrets: SecretsSet;
  lastError: string;
}

export interface AlertSettings {
  source: 'config' | 'page';
  readOnly: boolean;
  remindHours: number;
  destinations: DestinationSetting[];
  heartbeat: HeartbeatSetting;
}

export interface SendResult {
  destination: string;
  ok: boolean;
  error?: string;
}

// ---- notifications to browsers (GET /api/push) ----

export interface PushSubscriptionInfo {
  id: string;
  label: string;
  owner: string;
  mine: boolean;
  createdAt: string;
  lastOk: string | null;
  lastError: string;
  lastErrorAt: string | null;
}

export interface PushView {
  available: boolean;
  publicKey: string;
  subscriptions: PushSubscriptionInfo[];
}

// ---- folders (GET /api/folders?path=) ----

export interface FolderList {
  path: string;
  roots: string[];
  isRoot: boolean;
  entries: { name: string; link: boolean }[] | null;
  truncated: boolean;
  owner: { owner: string; group: string; mode: string } | null;
}

// ---- folder permissions (GET/PUT /api/folders/permissions) ----

export type Can = 'rw' | 'r' | 'none';

export interface PermLevel {
  bits: number;
  can: Can | ''; // '' when the bits are not one of the three offered
  words: string;
}

export interface NamedPerm extends PermLevel {
  kind: 'user' | 'group';
  name: string;
  id: number;
  known: boolean;
  effective: PermLevel;
  cutByMask: boolean;
}

export interface ListPerms {
  ownerCan: PermLevel;
  groupCan: PermLevel;
  othersCan: PermLevel;
  entries: NamedPerm[] | null;
  mask: PermLevel | null;
}

export interface FolderPerms extends ListPerms {
  path: string;
  isRoot: boolean;
  owner: { name: string; id: number; known: boolean };
  group: { name: string; id: number; known: boolean };
  mode: string;
  newFilesTakeGroup: boolean;
  setuid: boolean;
  sticky: boolean;
  defaults: ListPerms | null;
  acls: boolean;
  aclNote: string;
  filesystem: string;
  canChange: boolean;
  whyNot: string;
  version: string;
}

// What is inside a folder, counted before and during a change to everything
// inside. The name lists are the first 20 of each, for admins only (empty
// for everyone else).
export interface InsideCount {
  folders: number;
  files: number;
  skipped: number;
  hardLinks: number;
  hardLinksIncluded: boolean;
  failed: number;
  more: boolean;
  skippedNames: string[] | null;
  hardLinkNames: string[] | null;
  failures: string[] | null;
}

export interface InsideProgress extends InsideCount {
  done: number;
  changed: number;
  partly: number;
}

export interface PermRun {
  path: string;
  by: string;
  started: string;
  updated: string;
  finished: string | null;
  outcome: 'running' | 'done' | 'stopped' | 'failed' | 'interrupted';
  total: number;
  progress: InsideProgress;
  changes: string[] | null;
  before: string;
  message: string;
}

export interface FolderPermsView extends FolderPerms {
  shares: string[];
  notes: string[];
  warnings: string[];
  choices: { users: string[]; groups: string[]; usersError: string; groupsError: string };
  run: PermRun | null;
  runError: string;
  limit: number;
}

export interface PermChange {
  owner?: string;
  group?: string;
  ownerCan?: Can;
  groupCan?: Can;
  othersCan?: Can;
  newFilesTakeGroup?: boolean;
  grant?: { kind: 'user' | 'group'; name: string; can: Can }[];
  revoke?: { kind: 'user' | 'group'; name: string }[];
  defaultGrant?: { kind: 'user' | 'group'; name: string; can: Can }[];
  defaultRevoke?: { kind: 'user' | 'group'; name: string }[];
}

export interface PermPreview {
  before: FolderPerms;
  after: FolderPerms;
  changes: string[];
  notes: string[];
  warnings: string[] | null;
  inside: InsideCount | null;
  undo: string;
}

export interface PermResult {
  changes: string[];
  after: FolderPerms;
  run: PermRun | null;
}

// ---- API keys (GET/POST /api/keys) ----

export interface ApiKey {
  id: string;
  name: string;
  role: 'admin' | 'viewer' | 'monitor';
  // The first few characters, enough to recognise a key in a list.
  prefix: string;
  createdAt: string;
  lastUsedAt: string | null;
}

export interface ApiKeyList {
  keys: ApiKey[] | null;
}

// The only response that ever carries a key.
export interface ApiKeyCreated {
  key: string;
  entry: ApiKey;
}

// ---- apps that sign in by themselves (OAuth) ----

export interface OAuthRequest {
  id: string;
  client: { id: string; name: string; uri: string; redirectHost: string; redirectLocal: boolean; registeredAt: string | null; metadata?: boolean; idHost?: string };
  resource: string;
  roles: ('viewer' | 'admin')[];
  /** True when the app is asking for MCP and this server has changes over MCP off, so there is nothing to choose. */
  changesOff?: boolean;
  expiresAt: string;
}

export interface OAuthGrant {
  id: string;
  client: { id: string; name: string; uri: string };
  role: 'viewer' | 'admin';
  approvedBy: string;
  resource: string;
  createdAt: string;
  lastUsedAt: string | null;
}

// ---- folders from other servers ----

/** A folder from another server as it is sent: never its password back. */
export interface RemoteInput {
  protocol: 'smb' | 'nfs';
  server: string;
  share?: string;
  subfolder?: string;
  export?: string;
  mountPoint: string;
  readOnly: boolean;
  allowExec: boolean;
  onDemand: boolean;
  /** "" is automatic. */
  version: string;
  user?: string;
  domain?: string;
  owner?: string;
  group?: string;
  /** SMB only: required when adding; absent on a change keeps the stored one. */
  password?: string;
}

export interface RemoteFolder extends Omit<RemoteInput, 'password'> {
  /** Its units' name: systemd's escaping of the folder here. */
  id: string;
  source: string;
  units: string[];
  state: 'connected' | 'waiting' | 'down' | 'not-answering' | 'other';
  problem: string;
  sizeBytes: number | null;
  usedBytes: number | null;
  freeBytes: number | null;
  shares: string[];
  secrets: Record<string, boolean>;
  madeFolder: boolean;
}

export interface RemotesView {
  remotes: RemoteFolder[] | null;
  /** SMB and NFS mounts set outside diskyard, shown only. */
  outside: { source: string; mountPoint: string; type: string }[];
  outsideError: string;
  tools: Record<string, { installed: boolean; package: string; install: string }>;
  helper: { installed: boolean; message: string };
  owners: string[];
  groups: string[];
  choicesError: string;
  versions: Record<string, string[]>;
  checkedAt: string;
  error: string;
}
// ---- replication to another server (GET /api/replications) ----

export interface ReplicationTarget { host?: string; port?: number; user?: string; dataset?: string; path?: string }
export interface SnapshotKeep { frequent: number; hourly: number; daily: number; weekly: number; monthly: number }

// One run of a replication; while it runs, its progress.
export interface ReplicationRun {
  trigger: 'schedule' | 'catch-up' | 'after-snapshot' | 'manual' | string;
  unit: string;
  started: string;
  finished: string | null;
  outcome: 'running' | 'ok' | 'warning' | 'failed' | 'stopped';
  result: string;
  step: 'look' | 'snapshot' | 'send' | 'prune' | string;
  kind: string;
  target: string;
  sending: string;
  sent: string[] | null;
  resumed: boolean;
  raw: boolean;
  bytesSent: number;
  bytesTotal: number;
  snapshot: string;
  snapshotTime: string | null;
  taken: string;
  removed: string[] | null;
  durationSeconds: number;
}

export interface Replication {
  share: string;
  source: 'config' | 'page';
  target: ReplicationTarget;
  targetText: string;
  server: string;
  kind: 'zfs' | 'btrfs' | '';
  schedule: { afterSnapshots: boolean; own: boolean; at: string; days: string[] | null; dayOfMonth: number; takesSnapshot: boolean; text: string };
  limitKiB: number;
  keep: SnapshotKeep | null;
  lastRun: ReplicationRun | null;
  running: boolean;
  nextRun: string | null;
  here: { name: string; time: string | null } | null;
  there: { name: string; time: string | null } | null;
  behindSeconds: number | null;
  behind: boolean;
  encrypted: boolean;
  trusted: boolean;
  startError: string;
  reason: string;
  problems: string[] | null;
}

export interface ReplicationsView { replications: Replication[] | null; settingsError: string; checkedAt: string }

// What the page sends to set one up (POST /api/settings/replications).
export interface ReplicationInput { share: string; target: ReplicationTarget; schedule: ScheduleInput | null; limitKiB: number; keep: SnapshotKeep | null }

export interface ReplicationSetup { kind: 'zfs' | 'btrfs'; publicKey: string; steps: { text: string; command: string }[] | null; note: string; allow: string; encrypted: boolean }

export interface HostKey { type: string; fingerprint: string; trusted: boolean }
export interface HostScan { host: string; port: number; keys: HostKey[] | null; trusted: boolean; changed: boolean; trustedKeys: HostKey[] | null }
