<script lang="ts">
  import DocsLink from '../components/DocsLink.svelte';
  import { tick, untrack } from 'svelte';
  import { api, apiErr, requestError, fmtBytes } from '../lib/client';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { sortReplacementCandidates } from '../lib/helpers';
  import { fmtLastScrub, fmtPowerOn, unacknowledgedErrors } from '../lib/disks';
  import { isAdminSession } from '../lib/accounts';
  import { poolFill } from '../lib/overview';
  import {
    BTRFS_COMPRESSION,
    KIND_WORDS,
    defaultAdoptFolder,
    diskActionWords,
    diskFiles,
    diskHealth,
    diskMainAction,
    diskInArray,
    diskMoreActions,
    keepableDisks,
    type DiskAction,
    isSystemDisk,
    layoutWords,
    memberTone,
    pickNeed,
    poolActionWords,
    poolHealth,
    poolMainAction,
    poolMoreActions,
    storageProblems,
    type PoolAction,
  } from '../lib/storageView';
  import StorageMenu from '../components/StorageMenu.svelte';
  import TempChart from '../components/TempChart.svelte';
  import { diskTempLimits, diskTempSeries, type AlertLimitsLike } from '../lib/alertLimits';
  import { tempPoints, type TempPoint } from '../lib/diskTemp';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { diskBadge, groupDisks, memberPlace, placeName, poolWhat, sortPools } from '../lib/storageNames';
  import {
    CREATE_POOL_KINDS,
    STORAGE_FILESYSTEMS,
    actionAcceptsFilesystem,
    buildSnapRAIDReplaceInput,
    buildStorageOpRequest,
    canReaddCandidateDisk,
    canWipeDisk,
    defaultLayoutFor,
    defaultMountpointFor,
    initialSnapRAIDReplacePairs,
    layoutDiskRequirement,
    memberSelectionId,
    mountedBranchSuggestions,
    poolActions,
    poolLabel,
    pruneSelectedPaths,
    reconcileMemberSelection,
    reconcileReplacePairs,
    snapRAIDDataMembers,
    snapRAIDRecoveryAssessment,
    storageLayoutsFor,
    validatePoolName,
    type CreatePoolKind,
    type SnapRAIDReplacePair,
    type StorageFilesystem,
    type StorageKind,
    type StorageOpInput,
  } from '../lib/storage';
  import { confirmAction, toast, uiState } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import StoragePlanModal from '../components/StoragePlanModal.svelte';
  import StorageOperations from '../components/StorageOperations.svelte';
  import PlacementPreview from '../components/PlacementPreview.svelte';
  import PlacementFolders from '../components/PlacementFolders.svelte';
  import SnapRAIDReplaceForm from '../components/SnapRAIDReplaceForm.svelte';
  import MergerFSBranchesEditor from '../components/MergerFSBranchesEditor.svelte';
  import { activityLabel, followOperation } from '../lib/storageOps';
  import type { components } from '../lib/api.gen';

  type Report = components['schemas']['StorageReport'];
  type Disk = components['schemas']['Disk'];
  type Pool = components['schemas']['Pool'];
  type PoolMember = components['schemas']['PoolMember'];
  type Plan = components['schemas']['StoragePlan'];
  type RemoteMount = components['schemas']['RemoteMount'];
  type StorageOp = components['schemas']['StorageOperation'];

  type PoolPanelAction =
    | 'add_disk'
    | 'attach_disk'
    | 'replace_disk'
    | 'readd_disk'
    | 'remove_disk'
    | 'fix_array';

  let {
    liveTick = 0,
    liveTopic = '',
    readOnly = false,
    tab,
    onSelectTab,
  }: {
    liveTick?: number;
    liveTopic?: string;
    readOnly?: boolean;
    tab?: StorageTab;
    onSelectTab?: (tab: StorageTab) => unknown;
  } = $props();

  type StorageTab = 'pools' | 'folders' | 'remotes';
  let localSubtab = $state<StorageTab>('pools');
  const subtab = $derived(tab ?? localSubtab);
  async function selectSubtab(next: StorageTab) {
    if (next === subtab) return;
    if (onSelectTab) await onSelectTab(next);
    else if (await confirmDiscard()) localSubtab = next;
  }

  // Closing the pool action panel or opening another one resets its fields.
  async function closePoolAction(): Promise<boolean> {
    if (!(await confirmDiscard(['storage-pool-action']))) return false;
    activePoolAction = null;
    return true;
  }
  let session = $state<SessionLike | null>(null);
  let report = $state<Report | null>(null);
  let mounts = $state<RemoteMount[]>([]);
  let plan = $state<Plan | null>(null);
  let planErr = $state('');
  // Operations run in diskyardd; the page follows them while any runs.
  let operations = $state<StorageOp[]>([]);
  let planOp = $state<StorageOp | null>(null);
  let planOpStopping = $state(false);
  // Which operations run, as text: it changes when one starts or ends, not
  // with every answer about them.
  let runningIds = $derived(
    [...new Set([...operations, ...(planOp ? [planOp] : [])].filter((o) => o.status === 'running').map((o) => o.id))]
      .sort()
      .join(' '),
  );
  let err = $state('');
  let msg = $state('');

  // Busy flags to prevent double submits
  let loading = $state(false);
  let planningBusy = $state(false);
  let executingBusy = $state(false);
  let remoteSaving = $state(false);
  let remoteDeletingId = $state('');

  let isReadOnly = $derived(readOnly || isReadOnlySession(session));
  let isAdmin = $derived(!readOnly && isAdminSession(session));
  let allDisks = $derived<Disk[]>(report?.disks ?? []);
  let allPools = $derived<Pool[]>(report?.pools ?? []);
  let availableDisks = $derived<Disk[]>(allDisks.filter((d) => d.available));
  // Disks with files in use, which a new SnapRAID array keeps as they are.
  let poolRefs = $derived(allPools.map((p) => ({ label: poolLabel(p), name: p.name, kind: p.kind })));
  let keepable = $derived<Disk[]>(keepableDisks(allDisks, poolRefs));

  // A disk with files: its folder (first look) or compression (start using).
  let adoptOpen = $state('');
  let adoptMode = $state<'look' | 'use'>('look');
  let adoptFolder = $state('');
  let adoptCompression = $state('');

  // Create Pool: a step dialog — first the kind, then only that kind's
  // fields. Picking a kind moves on; Back returns.
  let createOpen = $state(false);
  let createPoolName = $state('archive');
  let createKind = $state<CreatePoolKind | ''>('');
  const createStep = $derived(createKind ? 2 : 1);
  let createDataChoices = $derived<Disk[]>(createKind === 'snapraid' ? [...availableDisks, ...keepable] : availableDisks);
  let createLayout = $state('mirror');
  let createFs = $state<StorageFilesystem>('ext4');
  let createMountpoint = $state('');
  let selectedDevs = $state<string[]>([]);
  let createParityDevs = $state<string[]>([]);
  let createBranches = $state<string[]>(['', '']);

  let createLayouts = $derived(storageLayoutsFor('create_pool', createKind));
  let createReq = $derived(layoutDiskRequirement('create_pool', createKind, createLayout));
  let createUsesFs = $derived(actionAcceptsFilesystem('create_pool', createKind));
  let createBranchSuggestions = $derived(
    createKind === 'mergerfs' ? mountedBranchSuggestions(allDisks, allPools, createBranches) : [],
  );
  let createHasBranches = $derived(createBranches.some((b) => b.trim().length > 0));

  // Import ZFS pool panel state
  let importOpen = $state(false);
  let importPoolName = $state('');

  // Unified per-pool action panel state
  let activePoolAction = $state<{ action: PoolPanelAction; pool: Pool } | null>(null);
  let actionLayout = $state('');
  let actionFs = $state<StorageFilesystem>('ext4');
  let actionDevs = $state<string[]>([]);
  let actionTargetMember = $state('');
  let actionReplacePairs = $state<SnapRAIDReplacePair[]>([{ member: '', device: '' }]);
  let actionMergerfsAddMode = $state<'disk' | 'branch'>('disk');
  let actionAddBranches = $state<string[]>(['']);
  let actionUseCustomTarget = $state(false);
  let actionCustomTarget = $state('');
  let actionUseCustomDev = $state(false);
  let actionCustomDev = $state('');
  let actionFixScope = $state<'bad' | 'disk'>('bad');

  let actionLayouts = $derived(
    activePoolAction ? storageLayoutsFor(activePoolAction.action, activePoolAction.pool.kind) : [],
  );
  let actionUsesFs = $derived(
    activePoolAction ? actionAcceptsFilesystem(activePoolAction.action, activePoolAction.pool.kind) : false,
  );
  let actionDiskReq = $derived(
    activePoolAction
      ? layoutDiskRequirement(activePoolAction.action, activePoolAction.pool.kind, actionLayout)
      : { min: 0, max: 0 },
  );
  let actionMemberCandidates = $derived.by(() => {
    if (!activePoolAction) return [] as PoolMember[];
    const { action, pool } = activePoolAction;
    if (pool.kind === 'snapraid' && (action === 'replace_disk' || action === 'fix_array')) {
      return sortReplacementCandidates(snapRAIDDataMembers<PoolMember>(pool));
    }
    return sortReplacementCandidates(pool.members);
  });
  let actionAddBranchSuggestions = $derived.by(() => {
    if (!activePoolAction || activePoolAction.action !== 'add_disk' || activePoolAction.pool.kind !== 'mergerfs') {
      return [] as string[];
    }
    const existing = (activePoolAction.pool.members ?? []).map((m) => memberSelectionId('mergerfs', m));
    return mountedBranchSuggestions(allDisks, allPools, [...existing, ...actionAddBranches]);
  });
  let snapReplaceAssessment = $derived.by(() => {
    if (!activePoolAction || activePoolAction.action !== 'replace_disk' || activePoolAction.pool.kind !== 'snapraid') {
      return null;
    }
    return snapRAIDRecoveryAssessment(activePoolAction.pool, actionReplacePairs);
  });
  let snapReplaceReady = $derived.by(() => {
    if (!snapReplaceAssessment || snapReplaceAssessment.blockers.length > 0) return false;
    if (actionReplacePairs.length < 1) return false;
    const members = new Set<string>();
    const devs = new Set<string>();
    for (const p of actionReplacePairs) {
      const m = p.member.trim();
      const d = p.device.trim();
      if (!m || !d || members.has(m) || devs.has(d)) return false;
      members.add(m);
      devs.add(d);
    }
    return true;
  });
  let readdCandidates = $derived.by(() => {
    if (!activePoolAction || activePoolAction.action !== 'readd_disk') return [] as Disk[];
    return allDisks.filter((d) => canReaddCandidateDisk(d, allPools, activePoolAction!.pool.name));
  });

  // Remote Mount form
  let rmName = $state('nas2-archive');
  let rmProto = $state<'nfs' | 'smb'>('nfs');
  let rmSource = $state('192.0.2.50:/srv/archive');
  let rmPoint = $state('/mnt/nas2');
  let rmUser = $state('');
  let rmPass = $state('');

  function memberId(m: PoolMember): string {
    return m.path || m.name;
  }

  // Remote mount form, opened from the tab's main button.
  let mountFormOpen = $state(false);

  let problems = $derived(
    storageProblems(allDisks, allPools.map((p) => ({ ...p, label: poolLabel(p) })), report?.problems ?? []),
  );

  // Which disk and pool rows are open, by "disk:sdb" and "pool:tank".
  let openRows = $state<Record<string, boolean>>({});

  // An open disk row shows its temperature over the last day, with the
  // warning limit from the alert settings. Each is fetched at most every 5 minutes.
  let alertLimits = $state<AlertLimitsLike | null>(null);
  let tempHistory = $state<Record<string, { at: number; points: TempPoint[] }>>({});
  async function loadTemp(d: Disk) {
    const series = diskTempSeries(d);
    const had = tempHistory[series];
    if (had && Date.now() - had.at < 5 * 60_000) return;
    tempHistory[series] = { at: Date.now(), points: had?.points ?? [] };
    const [hRes, aRes] = await Promise.all([
      api.GET('/api/v1/metrics/history', { params: { query: { range: '24h', prefix: series } } }).catch(() => null),
      alertLimits ? null : api.GET('/api/v1/alerts').catch(() => null),
    ]);
    if (aRes?.data?.settings?.limits) alertLimits = aRes.data.settings.limits;
    if (hRes?.data) tempHistory[series] = { at: Date.now(), points: tempPoints(hRes.data.series?.[series]) };
  }
  $effect(() => {
    for (const d of allDisks) if (openRows[`disk:${d.name}`]) untrack(() => void loadTemp(d));
  });
  function toggleRow(key: string) {
    openRows[key] = !openRows[key];
  }
  // A click anywhere on a row's line opens it, except on its buttons and menu.
  function lineClick(e: MouseEvent, key: string) {
    if ((e.target as HTMLElement).closest('button, a, input, label, [role="menu"]')) return;
    toggleRow(key);
    // The row itself takes focus only when a link leads to it.
    (e.currentTarget as HTMLElement).querySelector<HTMLElement>('.row-toggle')?.focus({ preventScroll: true });
  }

  function showCard(kind: 'disk' | 'pool', name: string) {
    openRows[`${kind}:${name}`] = true;
    const el = document.getElementById(`${kind}-${name}`);
    el?.scrollIntoView({ block: 'center' });
    el?.focus({ preventScroll: true });
  }

  // A link from an alert or the bell names a pool or disk: open it once the report is in.
  $effect(() => {
    const r = uiState.reveal;
    if (!r || (r.kind !== 'pool' && r.kind !== 'disk') || !report || subtab !== 'pools') return;
    untrack(() => {
      uiState.reveal = null;
      const kind = r.kind as 'pool' | 'disk';
      void tick().then(() => showCard(kind, r.name));
    });
  });

  let sortedPools = $derived(sortPools(allPools));
  let diskGroups = $derived(groupDisks(allDisks, allPools));

  // A pool member in words: the folder and the disk it is on for a joined
  // pool or SnapRAID ("disk1, WD Red Plus 4TB (sde)"), the disk for the rest.
  function memberDiskWords(p: Pool, m: PoolMember): string {
    const named = (d: Disk | undefined) => (d ? (d.model ? `${d.model} (${d.name})` : d.name) : '');
    if (p.kind === 'mergerfs' || p.kind === 'snapraid') {
      const parity = p.kind === 'snapraid' && /parity$/i.test(m.name);
      // A parity member is a file in a folder: name the folder.
      const path = parity && m.path ? m.path.replace(/\/[^/]*$/, '') : m.path;
      const place = memberPlace(path, m.name, allPools);
      const mounts = (d: Disk) => [
        ...(d.filesystems ?? []).map((f) => f.mountpoint ?? ''),
        ...allPools.filter((x) => x.mountpoint && (d.inUseBy ?? '').split(', ').includes(poolLabel(x))).map((x) => x.mountpoint ?? ''),
      ];
      const on = path ? allDisks.find((d) => mounts(d).some((mp) => mp && mp !== '/' && (path === mp || path.startsWith(mp + '/')))) : undefined;
      const disk = named(on);
      return `${place}${parity ? ' (parity)' : ''}${disk ? `, ${disk}` : ''}`;
    }
    const d = allDisks.find((x) => x.name === m.name || x.path === m.path || (x.byId && x.byId === m.path));
    return named(d) || m.name;
  }

  // A form that opens below the cards comes into view.
  function intoView(node: HTMLElement) {
    node.scrollIntoView?.({ block: 'nearest' });
  }

  function runPoolAction(p: Pool, a: PoolAction) {
    switch (a) {
      case 'sync':
        return void requestPlan({ action: 'sync_array', kind: 'snapraid', pool: p.name });
      case 'scrub':
        return void requestPlan({
          action: 'scrub_pool',
          kind: p.kind as StorageKind,
          pool: p.name,
          mountpoint: p.kind === 'btrfs' ? p.mountpoint || undefined : undefined,
        });
      case 'balance':
        return void requestPlan({ action: 'balance_pool', kind: 'btrfs', pool: p.name });
      case 'fix':
        return void openPoolAction('fix_array', p);
      case 'export':
        return void requestPlan({ action: 'export_pool', kind: 'zfs', pool: p.name });
      case 'destroy':
        return void requestPlan({ action: 'destroy_pool', kind: p.kind as StorageKind, pool: p.name });
      default:
        return void openPoolAction(a, p);
    }
  }

  // A disk card's buttons: a blank disk goes into a pool; a disk with files
  // is looked at read-only, then started using; Unmount and Wipe.
  function runDiskAction(d: Disk, a: DiskAction) {
    const fs = diskFiles(d).fs;
    switch (a) {
      case 'use_in_pool':
        return useDisk(d);
      case 'look':
        if (!fs) return;
        adoptOpen = d.path;
        openRows[`disk:${d.name}`] = true;
        adoptMode = 'look';
        adoptFolder = defaultAdoptFolder(d, fs);
        return;
      case 'start_using':
        if (!fs) return;
        if (fs.fsType === 'btrfs') {
          adoptOpen = d.path;
          openRows[`disk:${d.name}`] = true;
          adoptMode = 'use';
          adoptCompression = '';
          return;
        }
        return void requestPlan({ action: 'adopt_disk', kind: 'disk', layout: 'readwrite', devices: [fs.device] });
      case 'release':
        if (!fs) return;
        return void requestPlan({ action: 'release_disk', kind: 'disk', devices: [fs.device] });
      case 'wipe':
        return void requestPlan({ action: 'wipe_disk', kind: 'disk', devices: [d.path] });
    }
  }

  async function submitAdopt(e: SubmitEvent, d: Disk) {
    e.preventDefault();
    const fs = diskFiles(d).fs;
    if (!fs) return;
    const ok = await requestPlan(
      adoptMode === 'look'
        ? { action: 'adopt_disk', kind: 'disk', layout: 'readonly', devices: [fs.device], mountpoint: adoptFolder.trim() }
        : { action: 'adopt_disk', kind: 'disk', layout: 'readwrite', devices: [fs.device], compression: adoptCompression || undefined },
    );
    if (ok) adoptOpen = '';
  }

  // An unused disk's main button: start a new pool with it ticked.
  function useDisk(d: Disk) {
    if (!selectedDevs.includes(d.path)) toggleCreateDataDev(d.path);
    createOpen = true;
  }

  // A pick can replace the step that contains it, which drops focus to the
  // page; keep the keyboard inside the dialog so Escape keeps working.
  let createPoolCard = $state<HTMLDivElement | null>(null);
  $effect(() => {
    createStep;
    if (createOpen) createPoolCard?.focus();
  });

  async function closePoolForm() {
    if (!(await confirmDiscard(['storage-create-pool']))) return;
    clearDirty('storage-create-pool');
    createOpen = false;
    createKind = '';
  }

  // Back to the kind list; what was typed stays in case the same kind is picked again.
  function backToChoices() {
    createKind = '';
  }

  function actionTitle(action: PoolPanelAction, pool: Pool): string {
    switch (action) {
      case 'add_disk':
        return `Add a disk to ${pool.name}`;
      case 'attach_disk':
        return `Attach a disk to ${pool.name}`;
      case 'replace_disk':
        return `Replace a disk in ${pool.name}`;
      case 'readd_disk':
        return `Put a disk back in ${pool.name}`;
      case 'remove_disk':
        return `Remove a folder from ${pool.name}`;
      case 'fix_array':
        return `Repair ${pool.name}`;
    }
  }

  function reconcileStateWithReport(next: Report) {
    const nextDisks = next.disks ?? [];
    const nextPools = next.pools ?? [];
    const availPaths = nextDisks.filter((d) => d.available).map((d) => d.path);

    const keepPaths = keepableDisks(nextDisks, nextPools.map((p) => ({ label: poolLabel(p), name: p.name, kind: p.kind }))).map((d) => d.path);
    selectedDevs = pruneSelectedPaths(selectedDevs, [...availPaths, ...keepPaths]);
    createParityDevs = pruneSelectedPaths(
      createParityDevs,
      availPaths.filter((p) => !selectedDevs.includes(p)),
    );

    if (activePoolAction) {
      const freshPool = nextPools.find(
        (p) => p.kind === activePoolAction!.pool.kind && p.name === activePoolAction!.pool.name,
      );
      if (!freshPool) {
        const goneName = activePoolAction.pool.name;
        activePoolAction = null;
        msg = `Pool ${goneName} is gone, so its form was closed.`;
      } else {
        const act = activePoolAction.action;
        activePoolAction = { action: act, pool: freshPool };
        if (act === 'readd_disk') {
          const readdPaths = nextDisks
            .filter((d) => canReaddCandidateDisk(d, nextPools, freshPool.name))
            .map((d) => d.path);
          actionDevs = pruneSelectedPaths(actionDevs, readdPaths);
          if (actionDevs.length === 0 && readdPaths.length > 0 && !actionUseCustomDev) {
            actionDevs = [readdPaths[0]];
          }
        } else if (act === 'replace_disk' && freshPool.kind === 'snapraid') {
          const dataIds = snapRAIDDataMembers<PoolMember>(freshPool).map((m) => m.name);
          const unchanged = nextDisks.filter(d => {
            const old = allDisks.find(prev => prev.path === d.path);
            return d.available && old && old.byId === d.byId && old.serial === d.serial && old.sizeBytes === d.sizeBytes;
          });
          actionReplacePairs = reconcileReplacePairs(actionReplacePairs, dataIds, unchanged.map(d => d.path));
        } else if (act === 'add_disk' || act === 'attach_disk' || act === 'replace_disk') {
          actionDevs = pruneSelectedPaths(actionDevs, availPaths);
          if (
            (act === 'attach_disk' || act === 'replace_disk' || actionDiskReq.max === 1) &&
            actionDevs.length === 0 &&
            availPaths.length > 0
          ) {
            actionDevs = [availPaths[0]];
          }
        }
        if (
          act === 'attach_disk' ||
          (act === 'replace_disk' && freshPool.kind !== 'snapraid') ||
          act === 'remove_disk' ||
          act === 'fix_array'
        ) {
          const members =
            freshPool.kind === 'snapraid' && act === 'fix_array'
              ? snapRAIDDataMembers<PoolMember>(freshPool)
              : (freshPool.members ?? []);
          const ids = members.map((m) => memberSelectionId(freshPool.kind, m));
          actionTargetMember = reconcileMemberSelection(actionTargetMember, ids, false);
        }
      }
    }
  }

  // An operation ended while the page was loading, so what that load read may
  // be from before the end.
  let staleLoad = false;

  async function load(silent = false) {
    if (loading && silent) return;
    loading = true;
    if (!silent) err = '';
    try {
      const [stRes, , rmRes, sessRes] = await Promise.all([
        api.GET('/api/v1/storage').catch(requestError),
        loadOperations(),
        api.GET('/api/v1/remotes').catch(requestError),
        session ? Promise.resolve({ data: session, error: undefined }) : api.GET('/api/v1/session').catch(requestError),
      ]);
      if (sessRes.data) session = sessRes.data;
      if (stRes.error) {
        if (!silent) err = apiErr(stRes.error);
      } else if (stRes.data) {
        reconcileStateWithReport(stRes.data);
        report = stRes.data;
      }
      if (rmRes.data) mounts = rmRes.data.mounts ?? [];
    } finally {
      loading = false;
      if (staleLoad) {
        staleLoad = false;
        void load(true);
      }
    }
  }

  let ackBusy = $state('');

  async function acknowledgeErrors(d: Disk) {
    if (ackBusy || !d.serial || d.uncorrectableErrors == null) return;
    ackBusy = d.serial;
    try {
      const res = await api.POST('/api/v1/storage/disk-errors/acknowledge', {
        body: { serial: d.serial, uncorrectableErrors: d.uncorrectableErrors },
      }).catch(requestError);
      if (res.error) toast.err(apiErr(res.error));
      await load(true);
    } finally {
      ackBusy = '';
    }
  }

  async function loadOperations() {
    const res = await api.GET('/api/v1/storage/operations').catch(requestError);
    if (!res.data) return;
    const before = new Map([...(planOp ? [planOp] : []), ...operations].map((o) => [o.id, o.status]));
    operations = res.data.operations ?? [];
    if (planOp) {
      const one = await api.GET('/api/v1/storage/operations/{id}', { params: { path: { id: planOp.id } } }).catch(requestError);
      if (one.data && planOp && one.data.id === planOp.id) planOp = one.data;
    }
    // An operation that just ended changed the disks or pools.
    if (operations.some((o) => before.get(o.id) === 'running' && o.status !== 'running')) {
      if (loading) staleLoad = true;
      else void load(true);
    }
  }

  $effect(() => {
    if (runningIds) return followOperation(loadOperations);
  });

  async function stopPlanOp() {
    if (!planOp || planOpStopping) return;
    planOpStopping = true;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', { params: { path: { id: planOp.id } } }).catch(requestError);
      if (res.error) toast.err(apiErr(res.error));
      else planOp = res.data;
      await loadOperations();
    } finally {
      planOpStopping = false;
    }
  }

  function onCreateKindChange(nextKind: CreatePoolKind) {
    createKind = nextKind;
    createLayout = defaultLayoutFor('create_pool', nextKind);
    if (nextKind === 'mdadm' && validatePoolName('mdadm', createPoolName)) {
      createPoolName = 'md0';
    } else if (nextKind !== 'mdadm' && createPoolName === 'md0') {
      createPoolName = 'archive';
    }
    if (nextKind !== 'snapraid') {
      createParityDevs = [];
    }
    if (nextKind === 'mergerfs' && !createMountpoint.trim()) {
      createMountpoint = defaultMountpointFor('mergerfs', createPoolName);
    }
  }

  function toggleCreateDataDev(path: string) {
    if (selectedDevs.includes(path)) {
      selectedDevs = selectedDevs.filter((d) => d !== path);
    } else {
      selectedDevs = [...selectedDevs, path];
      createParityDevs = createParityDevs.filter((d) => d !== path);
    }
  }

  function toggleCreateParityDev(path: string) {
    if (createParityDevs.includes(path)) {
      createParityDevs = createParityDevs.filter((d) => d !== path);
    } else {
      createParityDevs = [...createParityDevs, path];
      selectedDevs = selectedDevs.filter((d) => d !== path);
    }
  }

  function toggleActionDev(path: string) {
    if (actionDevs.includes(path)) {
      actionDevs = actionDevs.filter((d) => d !== path);
    } else {
      actionDevs = [...actionDevs, path];
    }
  }

  async function openPoolAction(action: PoolPanelAction, pool: Pool) {
    if (isReadOnly || !(await closePoolAction())) return;
    err = '';
    msg = '';
    importOpen = false;
    activePoolAction = { action, pool };
    openRows[`pool:${pool.name}`] = true;
    actionLayout = defaultLayoutFor(action, pool.kind);
    actionFs = 'ext4';
    actionUseCustomTarget = false;
    actionCustomTarget = '';
    actionUseCustomDev = false;
    actionCustomDev = '';
    actionFixScope = 'bad';

    const members =
      pool.kind === 'snapraid' && (action === 'replace_disk' || action === 'fix_array')
        ? sortReplacementCandidates(snapRAIDDataMembers<PoolMember>(pool))
        : sortReplacementCandidates(pool.members);

    if (action === 'fix_array') {
      actionTargetMember = members[0]?.name ?? '';
    } else if (action === 'replace_disk' && pool.kind === 'snapraid') {
      actionTargetMember = '';
      actionReplacePairs = initialSnapRAIDReplacePairs(pool);
    } else if (action === 'remove_disk' || action === 'replace_disk' || action === 'attach_disk') {
      actionTargetMember = members[0] ? memberSelectionId(pool.kind, members[0]) : '';
      if (action === 'replace_disk' && members.length === 0 && (pool.kind === 'btrfs' || pool.kind === 'mdadm')) {
        actionUseCustomTarget = true;
      }
    } else {
      actionTargetMember = '';
    }

    if (action === 'add_disk' && pool.kind === 'mergerfs') {
      actionAddBranches = [''];
      actionMergerfsAddMode = availableDisks.length === 0 ? 'branch' : 'disk';
    }

    if (action === 'readd_disk') {
      const cands = allDisks.filter((d) => canReaddCandidateDisk(d, allPools, pool.name));
      actionDevs = cands[0] ? [cands[0].path] : [];
      if (cands.length === 0) actionUseCustomDev = true;
    } else if (action === 'attach_disk' || action === 'replace_disk') {
      const pre =
        selectedDevs.length === 1 && availableDisks.some((d) => d.path === selectedDevs[0])
          ? selectedDevs[0]
          : (availableDisks[0]?.path ?? '');
      actionDevs = pre ? [pre] : [];
    } else if (action === 'add_disk') {
      const req = layoutDiskRequirement('add_disk', pool.kind, actionLayout);
      if (req.max === 1) {
        const pre =
          selectedDevs.length >= 1 && availableDisks.some((d) => d.path === selectedDevs[0])
            ? selectedDevs[0]
            : (availableDisks[0]?.path ?? '');
        actionDevs = pre ? [pre] : [];
      } else {
        actionDevs = pruneSelectedPaths(
          selectedDevs,
          availableDisks.map((d) => d.path),
        );
      }
    } else {
      actionDevs = [];
    }
  }

  async function requestPlan(input: StorageOpInput): Promise<boolean> {
    if (isReadOnly || planningBusy || executingBusy) return false;
    err = '';
    msg = '';
    planErr = '';

    const built = buildStorageOpRequest(input, allDisks);
    if (!built.ok) {
      err = built.error;
      toast.err(err);
      return false;
    }

    planningBusy = true;
    try {
      const res = await api.POST('/api/v1/storage/plan', { body: built.body }).catch(requestError);
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
        return false;
      }
      plan = res.data;
      return true;
    } finally {
      planningBusy = false;
    }
  }

  async function submitCreatePool(e: SubmitEvent) {
    e.preventDefault();
    const kind = createKind;
    if (!kind) return;
    const ok = await requestPlan(
      kind === 'mergerfs'
        ? {
            action: 'create_pool',
            kind: 'mergerfs',
            pool: createPoolName,
            branches: createBranches.map((b) => b.trim()).filter(Boolean),
            mountpoint: createMountpoint.trim(),
          }
        : {
            action: 'create_pool',
            kind,
            pool: createPoolName,
            layout: createLayouts.length > 0 ? createLayout : undefined,
            devices: selectedDevs,
            parityDevices: kind === 'snapraid' ? createParityDevs : undefined,
            keep: kind === 'snapraid' ? selectedDevs.filter((p) => keepable.some((k) => k.path === p)) : undefined,
            filesystem: createUsesFs ? createFs : undefined,
            mountpoint: createMountpoint.trim() || undefined,
          },
    );
    if (ok) {
      createOpen = false;
      createKind = '';
    }
  }

  async function submitImportPool(e: SubmitEvent) {
    e.preventDefault();
    const ok = await requestPlan({
      action: 'import_pool',
      kind: 'zfs',
      pool: importPoolName,
    });
    if (ok) {
      importOpen = false;
    }
  }

  async function submitPoolAction(e: SubmitEvent) {
    e.preventDefault();
    if (!activePoolAction) return;
    const { action, pool } = activePoolAction;
    const kind = pool.kind as StorageKind;

    let input: StorageOpInput;
    switch (action) {
      case 'add_disk':
        if (kind === 'mergerfs' && actionMergerfsAddMode === 'branch') {
          input = {
            action: 'add_disk',
            kind: 'mergerfs',
            pool: pool.name,
            branches: actionAddBranches.map((b) => b.trim()).filter(Boolean),
          };
        } else {
          input = {
            action: 'add_disk',
            kind,
            pool: pool.name,
            layout: actionLayouts.length > 0 ? actionLayout : undefined,
            devices: actionDevs,
            filesystem: actionUsesFs ? actionFs : undefined,
          };
        }
        break;
      case 'attach_disk':
        input = {
          action: 'attach_disk',
          kind: 'zfs',
          pool: pool.name,
          devices: actionDevs,
          targetMember: actionUseCustomTarget ? actionCustomTarget : actionTargetMember,
        };
        break;
      case 'replace_disk':
        if (kind === 'snapraid') {
          input = buildSnapRAIDReplaceInput(pool.name, actionReplacePairs, actionFs);
        } else {
          input = {
            action: 'replace_disk',
            kind,
            pool: pool.name,
            devices: actionDevs,
            targetMember: actionUseCustomTarget ? actionCustomTarget : actionTargetMember,
            filesystem: actionUsesFs ? actionFs : undefined,
          };
        }
        break;
      case 'readd_disk':
        input = {
          action: 'readd_disk',
          kind: 'mdadm',
          pool: pool.name,
          devices: actionUseCustomDev ? [actionCustomDev] : actionDevs,
        };
        break;
      case 'remove_disk':
        input = {
          action: 'remove_disk',
          kind: 'mergerfs',
          pool: pool.name,
          targetMember: actionTargetMember,
        };
        break;
      case 'fix_array':
        input = {
          action: 'fix_array',
          kind: 'snapraid',
          pool: pool.name,
          targetMember: actionFixScope === 'disk' ? actionTargetMember : undefined,
        };
        break;
    }

    const ok = await requestPlan(input);
    if (ok) {
      activePoolAction = null;
    }
  }

  async function executePlan(confirmPhrase: string) {
    if (!plan || isReadOnly || executingBusy) return;
    err = '';
    planErr = '';
    const currentPlan = plan;
    executingBusy = true;
    try {
      const res = await api.POST('/api/v1/storage/execute', {
        body: { planId: currentPlan.planId, confirmPhrase },
      }).catch(requestError);
      if (res.error) {
        const message = apiErr(res.error);
        planErr = message;
        err = message;
        toast.err(message);
        return;
      }
      // The dialog stays open and follows the operation; it runs on the
      // server whatever happens to this page.
      planOp = res.data.operation;
      activePoolAction = null;
      selectedDevs = [];
      createParityDevs = [];
      createBranches = ['', ''];
      importPoolName = '';
      toast.ok(`Started: ${currentPlan.summary}`);
      await load(false);
    } finally {
      executingBusy = false;
    }
  }

  async function addRemoteMount(e: SubmitEvent) {
    e.preventDefault();
    if (isReadOnly || remoteSaving) return;
    err = '';
    msg = '';
    remoteSaving = true;
    try {
      const res = await api.POST('/api/v1/remotes', {
        body: {
          mount: {
            id: '',
            name: rmName.trim(),
            protocol: rmProto,
            source: rmSource.trim(),
            mountpoint: rmPoint.trim(),
            username: rmUser.trim(),
            mounted: false,
          },
          password: rmPass || undefined,
        },
      }).catch(requestError);
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        msg = `Connected ${rmSource.trim()} at ${rmPoint.trim()}.`;
        toast.ok(msg);
        rmPass = '';
        clearDirty('storage-remote-mount');
        mountFormOpen = false;
        await load(false);
      }
    } finally {
      remoteSaving = false;
    }
  }

  async function deleteRemoteMount(m: RemoteMount) {
    if (!m.id || isReadOnly || remoteDeletingId) return;
    const ok = await confirmAction({
      title: `Remove the remote mount "${m.name}"?`,
      message: `It stops showing at ${m.mountpoint}. Files on the other machine stay.`,
      confirmLabel: 'Remove',
      danger: false,
    });
    if (!ok) return;
    remoteDeletingId = m.id;
    try {
      const res = await api.DELETE('/api/v1/remotes/{id}', { params: { path: { id: m.id } } }).catch(requestError);
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        toast.ok(`Removed ${m.name}.`);
        await load(false);
      }
    } finally {
      remoteDeletingId = '';
    }
  }

  // Non-destructive live refresh: never clobbers open StoragePlanModal or user form input;
  // only prunes disks/pools that disappeared from the live inventory.
  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    const topic = liveTopic;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => void load(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      if (!topic || topic === 'storage' || topic === 'config') {
        untrack(() => void load(true));
      }
    }
  });
</script>

{#snippet diskPick(d: Disk, type: 'checkbox' | 'radio', group: string, checked: boolean, onchange: () => void, off: boolean, note: string)}
  {const h = $derived(diskHealth(d))}
  <label class={['choice disk-pick', { picked: checked, off }]}>
    <input {type} name={group} value={d.path} {checked} {onchange} disabled={planningBusy || off} />
    <span class="pick-text">
      <strong>{d.model || d.name}</strong>
      <span class="muted small">{fmtBytes(d.sizeBytes)}, {d.name}{note ? `, ${note}` : ''}</span>
    </span>
    {#if h.tone !== 'on'}<span class="badge state {h.tone}">{h.label}</span>{/if}
  </label>
{/snippet}

{#snippet memberPick(m: PoolMember, id: string, group: string, shown: string)}
  {const tone = $derived(memberTone(m.state))}
  {const errs = $derived((m.readErr ?? 0) + (m.writeErr ?? 0) + (m.cksumErr ?? 0))}
  <label class={['choice', { picked: actionTargetMember === id }]}>
    <input type="radio" name={group} value={id} bind:group={actionTargetMember} disabled={planningBusy} required />
    <span class="pick-text">
      <strong class="path">{shown}</strong>
      {#if m.path && m.path !== shown}<span class="muted small path">{m.path}</span>{/if}
    </span>
    {#if tone}<span class="badge state {tone}">{m.state}</span>{/if}
    {#if errs > 0}<span class="badge state broken">{errs} {errs === 1 ? 'error' : 'errors'}</span>{/if}
  </label>
{/snippet}

{#snippet fsChoice(name: string)}
  <div>
    <span class="field-title" id="{name}-title">Filesystem</span>
    <div class="segmented" role="radiogroup" aria-labelledby="{name}-title">
      {#each STORAGE_FILESYSTEMS as fs (fs)}
        <label class={{ picked: (name === 'create-fs' ? createFs : actionFs) === fs }}>
          {#if name === 'create-fs'}
            <input type="radio" {name} value={fs} bind:group={createFs} disabled={planningBusy} />
          {:else}
            <input type="radio" {name} value={fs} bind:group={actionFs} disabled={planningBusy} />
          {/if}
          {fs}
        </label>
      {/each}
    </div>
  </div>
{/snippet}

{#snippet poolActionForm()}
  {#if activePoolAction}
    {const { action, pool } = $derived(activePoolAction)}
    <form
      class="stack action-form"
      {@attach intoView}
      onsubmit={submitPoolAction}
      {@attach trackDirty({ id: 'storage-pool-action', label: 'the pool action', onDiscard: () => { activePoolAction = null; } })}
    >
      <div class="between">
        <h3>{actionTitle(action, pool)}</h3>
        <button class="btn sm" type="button" onclick={closePoolAction}>Cancel</button>
      </div>

      {#if action === 'add_disk'}
        {#if pool.kind === 'mergerfs'}
          <div class="choices">
            <label class={['choice', { picked: actionMergerfsAddMode === 'branch' }]}>
              <input type="radio" name="mergerfs-add-mode" value="branch" bind:group={actionMergerfsAddMode} disabled={planningBusy} />
              <span>An existing folder</span>
            </label>
            <label class={['choice', { picked: actionMergerfsAddMode === 'disk' }]}>
              <input type="radio" name="mergerfs-add-mode" value="disk" bind:group={actionMergerfsAddMode} disabled={planningBusy} />
              <span>A blank disk, formatted</span>
            </label>
          </div>
        {/if}

        {#if pool.kind === 'mergerfs' && actionMergerfsAddMode === 'branch'}
          <MergerFSBranchesEditor
            mode="single"
            bind:branches={actionAddBranches}
            suggestions={actionAddBranchSuggestions}
            disabled={planningBusy}
            placeholder="/mnt/disk3"
          />
        {:else}
          {#if actionLayouts.length > 1}
            <div>
              <span class="field-title">Layout</span>
              <div class="choices">
                {#each actionLayouts as l (l)}
                  {const w = $derived(layoutWords(pool.kind, l))}
                  <label class={['choice', { picked: actionLayout === l }]}>
                    <input type="radio" name="action-layout" value={l} bind:group={actionLayout} disabled={planningBusy} />
                    <span>{w.label}</span>
                  </label>
                {/each}
              </div>
            </div>
          {/if}

          {#if availableDisks.length === 0}
            <div class="notice bad flat">No blank disks. Wipe an unused disk or plug one in.</div>
          {:else}
            <div>
              <span class="field-title">{actionDiskReq.max === 1 ? 'Disk' : `Disks, ${pickNeed(actionDiskReq)}`}</span>
              <div class="choices">
                {#each availableDisks as d (d.path)}
                  {#if actionDiskReq.max === 1}
                    {@render diskPick(d, 'radio', 'action-disk', actionDevs[0] === d.path, () => (actionDevs = [d.path]), false, '')}
                  {:else}
                    {@render diskPick(d, 'checkbox', 'action-disks', actionDevs.includes(d.path), () => toggleActionDev(d.path), false, '')}
                  {/if}
                {/each}
              </div>
            </div>
          {/if}

          {#if actionUsesFs}
            <details class="reveal">
              <summary>More options</summary>
              {@render fsChoice('action-fs')}
            </details>
          {/if}
        {/if}
      {:else if action === 'attach_disk'}
        <div>
          <span class="field-title">Disk to mirror</span>
          {#if actionUseCustomTarget}
            <label class="field narrow">
              Disk group name
              <input type="text" bind:value={actionCustomTarget} placeholder="raidz1-0" autocomplete="off" spellcheck="false" disabled={planningBusy} required />
            </label>
          {:else}
            <div class="choices">
              {#each actionMemberCandidates as m (memberId(m))}
                {@render memberPick(m, memberId(m), 'attach-target-member', m.name)}
              {/each}
            </div>
          {/if}
        </div>
        <details class="reveal" open={actionUseCustomTarget}>
          <summary>More options</summary>
          <label class="tick">
            <input type="checkbox" bind:checked={actionUseCustomTarget} disabled={planningBusy} />
            <span>Widen a raidz group instead</span>
          </label>
        </details>

        <div>
          <span class="field-title">New disk</span>
          {#if availableDisks.length === 0}
            <div class="notice bad flat">No blank disks. Wipe an unused disk or plug one in.</div>
          {:else}
            <div class="choices">
              {#each availableDisks as d (d.path)}
                {@render diskPick(d, 'radio', 'attach-disk', actionDevs[0] === d.path, () => (actionDevs = [d.path]), false, '')}
              {/each}
            </div>
          {/if}
        </div>
      {:else if action === 'replace_disk'}
        {#if pool.kind === 'snapraid'}
          <SnapRAIDReplaceForm
            {pool}
            dataMembers={actionMemberCandidates}
            {availableDisks}
            disks={allDisks}
            bind:pairs={actionReplacePairs}
            bind:filesystem={actionFs}
            disabled={planningBusy}
          />
        {:else}
          <div>
            <span class="field-title">Disk to replace</span>
            {#if actionUseCustomTarget}
              <label class="field narrow">
                {pool.kind === 'btrfs' ? 'Missing devid' : 'Missing disk path'}
                <input
                  type="text"
                  bind:value={actionCustomTarget}
                  placeholder={pool.kind === 'btrfs' ? '2' : '/dev/sdb'}
                  autocomplete="off"
                  spellcheck="false"
                  disabled={planningBusy}
                  required
                />
              </label>
            {:else}
              <div class="choices">
                {#each actionMemberCandidates as m (memberSelectionId(pool.kind, m))}
                  {@render memberPick(m, memberSelectionId(pool.kind, m), 'replace-target-member', m.name)}
                {/each}
              </div>
            {/if}
          </div>
          {#if pool.kind === 'btrfs' || pool.kind === 'mdadm'}
            <details class="reveal" open={actionUseCustomTarget}>
              <summary>More options</summary>
              <label class="tick">
                <input type="checkbox" bind:checked={actionUseCustomTarget} disabled={planningBusy} />
                <span>The disk is missing</span>
              </label>
            </details>
          {/if}

          <div>
            <span class="field-title">New disk</span>
            {#if availableDisks.length === 0}
              <div class="notice bad flat">No blank disks. Wipe an unused disk or plug one in.</div>
            {:else}
              <div class="choices">
                {#each availableDisks as d (d.path)}
                  {@render diskPick(d, 'radio', 'replace-disk', actionDevs[0] === d.path, () => (actionDevs = [d.path]), false, '')}
                {/each}
              </div>
            {/if}
          </div>

          {#if actionUsesFs}
            <details class="reveal">
              <summary>More options</summary>
              {@render fsChoice('action-fs')}
            </details>
          {/if}
        {/if}
      {:else if action === 'readd_disk'}
        <div>
          <span class="field-title">Disk to put back</span>
          {#if actionUseCustomDev || readdCandidates.length === 0}
            <label class="field narrow">
              Device path
              <input type="text" bind:value={actionCustomDev} placeholder="/dev/sdb1" autocomplete="off" spellcheck="false" disabled={planningBusy} required />
            </label>
          {:else}
            <div class="choices">
              {#each readdCandidates as d (d.path)}
                {@render diskPick(d, 'radio', 'readd-disk', actionDevs[0] === d.path, () => (actionDevs = [d.path]), false, d.inUseBy ?? '')}
              {/each}
            </div>
          {/if}
        </div>
        {#if readdCandidates.length > 0}
          <details class="reveal" open={actionUseCustomDev}>
            <summary>More options</summary>
            <label class="tick">
              <input type="checkbox" bind:checked={actionUseCustomDev} disabled={planningBusy} />
              <span>Type a path instead</span>
            </label>
          </details>
        {/if}
      {:else if action === 'remove_disk'}
        <div class="choices">
          {#each actionMemberCandidates as m (memberId(m))}
            {@render memberPick(m, memberId(m), 'remove-branch', memberId(m))}
          {/each}
        </div>
      {:else if action === 'fix_array'}
        <div class="choices">
          <label class={['choice', { picked: actionFixScope === 'bad' }]}>
            <input type="radio" name="fix-scope" value="bad" bind:group={actionFixScope} disabled={planningBusy} />
            <span>Fix the blocks the last scrub found</span>
          </label>
          {#if actionMemberCandidates.length > 0}
            <label class={['choice', { picked: actionFixScope === 'disk' }]}>
              <input type="radio" name="fix-scope" value="disk" bind:group={actionFixScope} disabled={planningBusy} />
              <span>Rebuild a disk from parity</span>
            </label>
          {/if}
        </div>
        {#if actionFixScope === 'disk'}
          <div>
            <span class="field-title">Disk to rebuild</span>
            <div class="choices">
              {#each actionMemberCandidates as m (m.name)}
                {@render memberPick(m, m.name, 'fix-disk', m.name)}
              {/each}
            </div>
          </div>
        {/if}
      {/if}

      <div class="form-acts">
        <button
          class="btn primary"
          type="submit"
          disabled={planningBusy ||
            (action === 'add_disk' && pool.kind === 'mergerfs' && actionMergerfsAddMode === 'branch'
              ? !actionAddBranches[0]?.trim()
              : action === 'replace_disk' && pool.kind === 'snapraid'
                ? !snapReplaceReady
                : (action === 'add_disk' || action === 'attach_disk' || action === 'replace_disk') &&
                  (availableDisks.length === 0 || actionDevs.length < actionDiskReq.min))}
        >
          {planningBusy ? 'Planning…' : 'Continue'}
        </button>
      </div>
    </form>
  {/if}
{/snippet}

{#snippet adoptForm(d: Disk)}
  <form class="stack action-form" onsubmit={(e) => submitAdopt(e, d)}>
    {#if adoptMode === 'look'}
      <label class="field">
        Mountpoint
        <input type="text" bind:value={adoptFolder} autocomplete="off" spellcheck="false" disabled={planningBusy} required />
      </label>
    {:else}
      <div>
        <span class="field-title" id="adopt-compression-{d.name}-title">Compression</span>
        <div class="segmented" role="radiogroup" aria-labelledby="adopt-compression-{d.name}-title">
          {#each BTRFS_COMPRESSION as c (c.value)}
            <label class={{ picked: adoptCompression === c.value }}>
              <input type="radio" name="adopt-compression-{d.name}" value={c.value} bind:group={adoptCompression} disabled={planningBusy} />
              {c.label}
            </label>
          {/each}
        </div>
      </div>
    {/if}
    <div class="form-acts">
      <button class="btn primary" type="submit" disabled={planningBusy}>{planningBusy ? 'Planning…' : 'Continue'}</button>
      <button class="btn" type="button" disabled={planningBusy} onclick={() => (adoptOpen = '')}>Cancel</button>
    </div>
  </form>
{/snippet}

<div class="page-head head">
  <h1>Storage</h1>
  <div class="head-acts">
    {#if subtab === 'pools' && !isReadOnly && report}
      <button class="btn primary" type="button" disabled={planningBusy} onclick={() => (createOpen = true)}>Create pool</button>
    {/if}
    <StorageMenu
      variant="button"
      label="More"
      items={[
        { id: 'rescan', label: loading ? 'Rescanning…' : 'Rescan', disabled: loading },
        ...(subtab === 'pools' && !isReadOnly ? [{ id: 'import', label: 'Import ZFS pool', disabled: planningBusy }] : []),
      ]}
      onPick={async (id) => {
        if (id === 'rescan') void load(false);
        else if (id === 'import' && (await closePoolAction())) importOpen = true;
      }}
    />
    <DocsLink section="storage" label="Storage" />
  </div>
</div>


<div class="subtabs" role="tablist" aria-label="Storage sections">
  <button
    type="button"
    role="tab"
    aria-selected={subtab === 'pools'}
    class="subtab {subtab === 'pools' ? 'active' : ''}"
    onclick={() => selectSubtab('pools')}
  >
    Disks & Pools
  </button>
  <button
    type="button"
    role="tab"
    aria-selected={subtab === 'folders'}
    class="subtab {subtab === 'folders' ? 'active' : ''}"
    onclick={() => selectSubtab('folders')}
  >
    Folders
  </button>
  <button
    type="button"
    role="tab"
    aria-selected={subtab === 'remotes'}
    class="subtab {subtab === 'remotes' ? 'active' : ''}"
    onclick={() => selectSubtab('remotes')}
  >
    Remote mounts ({mounts.length})
  </button>
</div>

{#if err}<div class="notice bad" role="alert">{err}</div>{/if}
{#if msg}<div class="notice ok" role="status">{msg}</div>{/if}

{#if subtab === 'pools'}
  {#if problems.length > 0}
    <section class="problems" role="alert" aria-label="Problems">
      <ul class="looks">
        {#each problems as pr, i (i)}
          <li class={pr.tone}>
            <span class="look-text">{pr.text}</span>
            {#if pr.target}
              <button class="btn sm" type="button" aria-label="Show {pr.target.kind} {pr.target.name}" onclick={() => showCard(pr.target!.kind, pr.target!.name)}>
                Show
              </button>
            {/if}
          </li>
        {/each}
      </ul>
    </section>
  {/if}

  <StorageOperations mode="running" {operations} readOnly={isReadOnly} onChanged={() => void loadOperations()} />

  {#if report}
    <section class="pool-list" aria-labelledby="pools-h">
      <h2 id="pools-h" class="section-h">Pools</h2>
      {#if allPools.length === 0}
        <p class="empty-line">
          <span class="muted">No pools.</span>
          {#if !isReadOnly}<button class="btn sm" type="button" disabled={planningBusy} onclick={() => (importOpen = true)}>Import ZFS pool</button>{/if}
        </p>
      {:else}
        <ul class="rows pool-rows">
          {#each sortedPools as p (p.kind + '/' + p.name)}
            {const key = $derived(`pool:${p.name}`)}
            {const isOpen = $derived(!!openRows[key])}
            {const title = $derived(placeName(p))}
            {const flags = $derived(poolActions(p))}
            {const h = $derived(poolHealth(p))}
            {const main = $derived(poolMainAction(p, flags))}
            {const urgent = $derived((h.tone !== 'on' && !p.activity && (main === 'replace_disk' || main === 'readd_disk' || main === 'fix')) || main === 'balance' ? main : null)}
            {const menu = $derived(poolMoreActions(flags, urgent))}
            {const fill = $derived(poolFill(p, fmtBytes))}
            <li class={['row', { open: isOpen }]} id="pool-{p.name}" data-pool={p.name} tabindex="-1">
              <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
              <div class="row-line" onclick={(e) => lineClick(e, key)}>
                <button class="row-toggle" type="button" aria-expanded={isOpen} aria-controls="pool-{p.name}-detail" aria-label="Details of {title}" onclick={() => toggleRow(key)}>
                  <ChevronRight size={15} aria-hidden="true" />
                </button>
                <span class="row-title">{title}</span>
                {#if p.activity}
                  <span class="row-cell activity">{activityLabel(p.activity)}</span>
                {:else}
                  <span class="row-cell muted">{poolWhat(p, allPools)}</span>
                {/if}
                <span class="row-cell fill">
                  {#if p.sizeBytes > 0}
                    <span class="meter thin {fill.cls}" role="meter" aria-label="{title} used" aria-valuemin="0" aria-valuemax="100" aria-valuenow={fill.pct}><span style="width: {fill.pct}%"></span></span>
                    <span class="fill-text">{fmtBytes(p.usedBytes)} of {fmtBytes(p.sizeBytes)}</span>
                  {/if}
                </span>
                <span class="row-end">
                  {#if h.tone !== 'on'}<span class="badge state {h.tone}">{h.label}</span>{/if}
                  {#if !isReadOnly && urgent}
                    <button class="btn sm primary" type="button" disabled={planningBusy} onclick={() => runPoolAction(p, urgent)}>
                      {poolActionWords(urgent, flags).label}
                    </button>
                  {/if}
                  {#if !isReadOnly}
                    <StorageMenu
                      label="Actions for {title}"
                      items={menu.map((a) => ({ id: a, ...poolActionWords(a, flags), disabled: planningBusy }))}
                      onPick={(id) => runPoolAction(p, id as PoolAction)}
                    />
                  {/if}
                </span>
              </div>
              {#if isOpen}
                <div class="row-detail" id="pool-{p.name}-detail">
                  <dl class="kv">
                    {#if title !== p.name}<dt>Name</dt><dd>{p.name}</dd>{/if}
                    <dt>Kind</dt><dd>{KIND_WORDS[p.kind]?.label ?? p.kind}{p.layout && p.kind !== 'mergerfs' && p.kind !== 'snapraid' ? `, ${layoutWords(p.kind, p.layout).label.toLowerCase()}` : ''}</dd>
                    {#if p.mountpoint}<dt>Folder</dt><dd class="path">{p.mountpoint}</dd>{/if}
                    {#if p.sizeBytes > 0}<dt>Space</dt><dd>{fill.text}, {fmtBytes(p.freeBytes)} free</dd>{/if}
                    {#if p.allocation}<dt>Unallocated</dt><dd>{fmtBytes(p.allocation.unallocatedBytes)}</dd>{/if}
                    {#if p.allocation && p.allocation.metadataTotalBytes > 0}<dt>Metadata</dt><dd>{fmtBytes(p.allocation.metadataUsedBytes)} of {fmtBytes(p.allocation.metadataTotalBytes)}</dd>{/if}
                    {#if p.lastScrub}<dt>Last check</dt><dd>{fmtLastScrub(p.lastScrub)}</dd>{/if}
                    {#if p.activity}<dt>Now</dt><dd>{activityLabel(p.activity)}</dd>{/if}
                    {#if (p.members ?? []).length > 0}
                      <dt>{p.kind === 'mergerfs' ? 'Folders' : 'Disks'}</dt>
                      <dd>
                        <ul class="members" aria-label="Disks in {title}">
                          {#each p.members ?? [] as m (m.name + (m.path ?? ''))}
                            {const tone = $derived(memberTone(m.state))}
                            {const errs = $derived((m.readErr ?? 0) + (m.writeErr ?? 0) + (m.cksumErr ?? 0))}
                            <li title={m.path || m.name}>
                              <span>{memberDiskWords(p, m)}</span>
                              {#if tone}<span class="badge state {tone}">{m.state}</span>{/if}
                              {#if errs > 0}<span class="badge state broken">{errs} {errs === 1 ? 'error' : 'errors'}</span>{/if}
                            </li>
                          {/each}
                        </ul>
                      </dd>
                    {/if}
                  </dl>
                  {#if !isReadOnly && activePoolAction && activePoolAction.pool.name === p.name && activePoolAction.pool.kind === p.kind}
                    {@render poolActionForm()}
                  {/if}
                </div>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}

  {#if !isReadOnly && importOpen}
    <form class="stack panel" {@attach intoView} onsubmit={submitImportPool} {@attach trackDirty({ id: 'storage-import-pool', label: 'the pool import' })}>
      <div class="between">
        <h2>Import a ZFS pool</h2>
        <button class="btn sm" type="button" onclick={() => (importOpen = false)}>Close</button>
      </div>
      <label class="field narrow">
        Pool name
        <input type="text" bind:value={importPoolName} placeholder="tank" autocomplete="off" spellcheck="false" required disabled={planningBusy} />
      </label>
      <div class="form-acts">
        <button class="btn primary" type="submit" disabled={planningBusy || !importPoolName.trim()}>
          {planningBusy ? 'Checking…' : 'Continue'}
        </button>
      </div>
    </form>
  {/if}

  {#if !isReadOnly && createOpen}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div
      class="modal-backdrop"
      role="presentation"
      onclick={(e) => { if (e.target === e.currentTarget) void closePoolForm(); }}
      onkeydown={(e) => { if (e.key === 'Escape' && !uiState.confirm) { e.stopPropagation(); void closePoolForm(); } }}
    >
      <div
        class="modal-card flow panel"
        role="dialog"
        aria-modal="true"
        aria-label="Create pool"
        tabindex="-1"
        bind:this={createPoolCard}
      >
      <form
        class="stack"
        id="create-pool"
        onsubmit={submitCreatePool}
        {@attach trackDirty({ id: 'storage-create-pool', label: 'the new pool', onDiscard: () => { createOpen = false; createKind = ''; } })}
      >
        <div class="flow-bar">
          {#if createStep > 1}
            <button class="flow-back" type="button" onclick={backToChoices}>
              <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M10 3 5 8l5 5" /></svg>
              Back
            </button>
          {:else}
            <span></span>
          {/if}
          <span class="flow-steps" role="img" aria-label="Step {createStep} of 2">
            {#each [1, 2] as n}<span class={{ done: n <= createStep }}></span>{/each}
          </span>
          <button class="flow-close" type="button" aria-label="Close" onclick={closePoolForm}>
            <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="m3.5 3.5 9 9m0-9-9 9" /></svg>
          </button>
        </div>
        <h2 id="create-pool-title" class="flow-title" aria-live="polite">
          {createStep === 1 ? 'New pool' : KIND_WORDS[createKind]?.label}
        </h2>

        {#if createStep === 1}
          <div role="group" aria-labelledby="create-pool-title">
            <div class="ways">
              {#each CREATE_POOL_KINDS as k (k)}
                <button type="button" class="pick" onclick={() => onCreateKindChange(k)}>
                  <span class="pick-name">{KIND_WORDS[k].label}</span>
                </button>
              {/each}
            </div>
          </div>
        {/if}

        {#if createStep === 2 && createKind}
          <label class="field narrow">
            Name
            <input
              type="text"
              bind:value={createPoolName}
              placeholder={createKind === 'mdadm' ? 'md0' : 'archive'}
              autocomplete="off"
              spellcheck="false"
              disabled={planningBusy}
              pattern={createKind === 'mdadm' ? 'md[0-9]{1,4}' : undefined}
              required
            />
          </label>

          {#if createLayouts.length > 1}
            <div>
              <span class="field-title">Layout</span>
              <div class="choices">
                {#each createLayouts as l (l)}
                  {const w = $derived(layoutWords(createKind, l))}
                  <label class={['choice', { picked: createLayout === l }]}>
                    <input type="radio" name="create-layout" value={l} bind:group={createLayout} disabled={planningBusy} />
                    <span>{w.label}</span>
                  </label>
                {/each}
              </div>
            </div>
          {/if}

          {#if createKind === 'mergerfs'}
            <MergerFSBranchesEditor mode="multi" bind:branches={createBranches} suggestions={createBranchSuggestions} disabled={planningBusy} />
            <label class="field narrow">
              Mountpoint
              <input
                type="text"
                bind:value={createMountpoint}
                placeholder={defaultMountpointFor(createKind, createPoolName)}
                autocomplete="off"
                spellcheck="false"
                disabled={planningBusy}
                required
              />
            </label>
          {:else if createDataChoices.length === 0}
            <div class="notice bad flat">No blank disks. Wipe an unused disk or plug one in.</div>
          {:else}
            <div>
              <span class="field-title">{createKind === 'snapraid' ? 'Data disks' : 'Disks'}, {pickNeed(createReq)}</span>
              <div class="choices">
                {#each createDataChoices as d (d.path)}
                  {@render diskPick(d, 'checkbox', 'create-disks', selectedDevs.includes(d.path), () => toggleCreateDataDev(d.path), false, keepable.includes(d) ? 'keeps what is on it' : '')}
                {/each}
              </div>
            </div>
            {#if createKind === 'snapraid'}
              <div>
                <span class="field-title">Parity disks, Pick 1 to 6, each as big as the largest data disk</span>
                <div class="choices">
                  {#each availableDisks as d (d.path)}
                    {const usedAsData = $derived(selectedDevs.includes(d.path))}
                    {@render diskPick(d, 'checkbox', 'create-parity', createParityDevs.includes(d.path), () => toggleCreateParityDev(d.path), usedAsData, usedAsData ? 'data' : '')}
                  {/each}
                </div>
              </div>
            {/if}
          {/if}

          {#if createKind !== 'mergerfs'}
            <details class="reveal">
              <summary>More options</summary>
              <div class="stack">
                {#if createUsesFs}{@render fsChoice('create-fs')}{/if}
                <label class="field narrow">
                  Mountpoint
                  <input
                    type="text"
                    bind:value={createMountpoint}
                    placeholder={defaultMountpointFor(createKind, createPoolName)}
                    autocomplete="off"
                    spellcheck="false"
                    disabled={planningBusy}
                  />
                </label>
              </div>
            </details>
          {/if}

          <div class="form-acts">
            <button
              class="btn primary"
              type="submit"
              disabled={planningBusy ||
                (createKind === 'mergerfs'
                  ? !createPoolName.trim() || !createMountpoint.trim() || !createHasBranches
                  : createDataChoices.length === 0 ||
                    selectedDevs.length < createReq.min ||
                    (createReq.exact !== undefined && selectedDevs.length !== createReq.exact) ||
                    (createKind === 'snapraid' && (createParityDevs.length < 1 || createParityDevs.length > 6)))}
            >
              {planningBusy ? 'Planning…' : 'Continue'}
            </button>
          </div>
        {/if}
      </form>
      </div>
    </div>
  {/if}

  {#if report}
    <section class="disks" aria-labelledby="disks-h">
      <h2 id="disks-h" class="section-h">Disks</h2>
      {#if allDisks.length === 0}
        <p class="muted">No disks found.</p>
      {:else}
        {#each diskGroups as g (g.group)}
          <h3 class="group-h" id="disks-{g.group}">{g.label}</h3>
          <ul class={['rows disk-rows', { quiet: g.group === 'system' }]} aria-labelledby="disks-{g.group}">
            {#each g.disks as { disk: d, role } (d.path)}
              {const key = $derived(`disk:${d.name}`)}
              {const isOpen = $derived(!!openRows[key])}
              {const badge = $derived(diskBadge(d))}
              {const system = $derived(isSystemDisk(d))}
              {const wipeable = $derived(!isReadOnly && !system && canWipeDisk(d, allPools))}
              {const main = $derived(diskMainAction(d))}
              {const urgent = $derived(main === 'look' || main === 'start_using' ? main : null)}
              {const menu = $derived([...(main && main !== urgent ? [main] : []), ...diskMoreActions(d, wipeable, diskInArray(d, poolRefs))])}
              {const files = $derived(diskFiles(d))}
              {const temps = $derived(tempHistory[diskTempSeries(d)]?.points ?? [])}
              <li class={['row', { open: isOpen }]} id="disk-{d.name}" data-disk={d.name} tabindex="-1">
                <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
                <div class="row-line" onclick={(e) => lineClick(e, key)}>
                  <button class="row-toggle" type="button" aria-expanded={isOpen} aria-controls="disk-{d.name}-detail" aria-label="Details of {d.model || d.name} ({d.name})" onclick={() => toggleRow(key)}>
                    <ChevronRight size={15} aria-hidden="true" />
                  </button>
                  <span class="row-title disk-title">
                    <span class="model">{d.model || d.name}</span>
                    {#if d.model}<span class="dev">{d.name}</span>{/if}
                  </span>
                  <span class="row-cell disk-facts">
                    <span>{fmtBytes(d.sizeBytes)}</span>
                    <span class="muted">{d.health === 'asleep' ? 'Asleep' : d.tempC != null ? `${d.tempC}°C` : ''}</span>
                  </span>
                  <span class="row-cell use">{role.text}</span>
                  <span class="row-end">
                    {#if badge}<span class="badge {badge.tone ? `state ${badge.tone}` : ''}">{badge.label}</span>{/if}
                    {#if !isReadOnly && urgent && adoptOpen !== d.path}
                      <button class="btn sm primary" type="button" disabled={planningBusy} onclick={() => runDiskAction(d, urgent)}>{diskActionWords(urgent).label}</button>
                    {/if}
                    {#if !isReadOnly}
                      <StorageMenu
                        label="Actions for {d.model || d.name} ({d.name})"
                        items={menu.map((a) => ({ id: a, ...diskActionWords(a), disabled: planningBusy }))}
                        onPick={(id) => runDiskAction(d, id as DiskAction)}
                      />
                    {/if}
                  </span>
                </div>
                {#if isOpen}
                  <div class="row-detail" id="disk-{d.name}-detail">
                    <dl class="kv">
                      <dt>Device</dt><dd class="path">{d.path}</dd>
                      {#if d.byId}<dt>ID</dt><dd class="path">{d.byId}</dd>{/if}
                      {#if d.serial}<dt>Serial</dt><dd>{d.serial}</dd>{/if}
                      {#if d.transport}<dt>Interface</dt><dd>{d.transport.toUpperCase()}{d.rotational ? ', HDD' : ''}</dd>{/if}
                      {#if d.tempC != null}<dt>Temperature</dt><dd>{d.tempC}°C</dd>{/if}
                      {#if d.maxTempC != null}<dt>Peak temperature</dt><dd>{d.maxTempC}°C</dd>{/if}
                      {#if d.uncorrectableErrors != null}
                        <dt>Uncorrectable errors</dt>
                        <dd>
                          {d.uncorrectableErrors}
                          {#if isAdmin && d.serial && unacknowledgedErrors(d) > 0}
                            <button class="btn sm" type="button" disabled={!!ackBusy} onclick={() => acknowledgeErrors(d)}>Acknowledge</button>
                          {/if}
                        </dd>
                      {/if}
                      {#if d.linkErrors != null}<dt>CRC errors</dt><dd>{d.linkErrors}</dd>{/if}
                      <dt>Powered on</dt><dd>{fmtPowerOn(d.powerHours)}</dd>
                      <dt>Health</dt><dd>{d.health === 'asleep' ? `Asleep${d.lastHealth ? `, last reading ${diskHealth({ health: d.lastHealth }).label.toLowerCase()}` : ''}` : diskHealth(d).label}{d.healthNote ? `: ${d.healthNote}` : ''}</dd>
                      {#if d.lastSelfTest}<dt>Self-test</dt><dd>{d.lastSelfTest}</dd>{/if}
                      {#if d.inUseBy}<dt>Used by</dt><dd>{d.inUseBy}</dd>{/if}
                      {#each d.filesystems ?? [] as f (f.device)}
                        <dt>Filesystem</dt><dd>{f.fsType}{f.label ? ` "${f.label}"` : ''} on <span class="path">{f.device}</span>{f.mountpoint ? `, at ${f.mountpoint}` : ', not mounted'}{f.readOnly ? ', read-only' : ''}</dd>
                      {/each}
                    </dl>
                    {#if temps.length > 1}
                      {const t1 = $derived(Date.now() / 1000)}
                      <TempChart
                        points={temps}
                        t0={Math.max(t1 - 86400, Math.min(temps[0].ts, t1 - 3 * 3600))}
                        {t1}
                        now={t1}
                        warn={diskTempLimits(d, alertLimits).warn}
                        label="Temperature of {d.model || d.name} ({d.name}) over 24 hours"
                      />
                    {/if}
                    {#if !isReadOnly && adoptOpen === d.path && files.fs}
                      {@render adoptForm(d)}
                    {/if}
                  </div>
                {/if}
              </li>
            {/each}
          </ul>
        {/each}
      {/if}
    </section>

    <StorageOperations mode="recent" {operations} readOnly={isReadOnly} onChanged={() => void loadOperations()} />

    {#if !isReadOnly}
      <div class="below"><PlacementPreview /></div>
    {/if}
  {/if}
{:else if subtab === 'folders'}
  <PlacementFolders readOnly={isReadOnly} />
{:else}
  <section class="stack mount-list" aria-labelledby="mounts-h">
    <div class="page-head">
      <h2 id="mounts-h">Remote mounts</h2>
      {#if !isReadOnly && !mountFormOpen}
        <button class="btn primary" type="button" onclick={() => (mountFormOpen = true)}>Add remote mount</button>
      {/if}
    </div>

    {#if mounts.length === 0}
      <p class="muted">No remote mounts.</p>
    {:else}
      <ul class="rows mount-rows">
        {#each mounts as m (m.id || m.name)}
          {const key = $derived(`mount:${m.id || m.name}`)}
          {const isOpen = $derived(!!openRows[key])}
          <li class={['row', { open: isOpen }]} data-mount={m.name}>
            <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
            <div class="row-line" onclick={(e) => lineClick(e, key)}>
              <button class="row-toggle" type="button" aria-expanded={isOpen} aria-controls="mount-{m.id || m.name}-detail" aria-label="Details of {m.name}" onclick={() => toggleRow(key)}>
                <ChevronRight size={15} aria-hidden="true" />
              </button>
              <span class="row-title">{m.name}</span>
              <span class="row-cell muted"><span class="path">{m.source}</span> at <span class="path">{m.mountpoint}</span></span>
              <span class="row-end">
                {#if !m.mounted}<span class="badge state broken">Not connected</span>{/if}
                {#if !isReadOnly}
                  <StorageMenu
                    label="Actions for {m.name}"
                    items={[{ id: 'remove', label: remoteDeletingId === m.id ? 'Removing…' : 'Remove', disabled: remoteDeletingId === m.id }]}
                    onPick={() => deleteRemoteMount(m)}
                  />
                {/if}
              </span>
            </div>
            {#if isOpen}
              <div class="row-detail" id="mount-{m.id || m.name}-detail">
                <dl class="kv">
                  <dt>From</dt><dd class="path">{m.source}</dd>
                  <dt>Mountpoint</dt><dd class="path">{m.mountpoint}</dd>
                  <dt>Protocol</dt><dd>{m.protocol.toUpperCase()}{m.username ? `, as ${m.username}` : ''}</dd>
                  <dt>State</dt><dd>{m.mounted ? 'Connected' : m.status ? `Not connected: ${m.status}` : 'Not connected'}</dd>
                </dl>
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}

    {#if !isReadOnly && mountFormOpen}
      <form class="stack panel" {@attach intoView} onsubmit={addRemoteMount} {@attach trackDirty({ id: 'storage-remote-mount', label: 'the remote mount' })}>
        <div class="between">
          <h2>Add a remote mount</h2>
          <button class="btn sm" type="button" onclick={() => (mountFormOpen = false)}>Close</button>
        </div>
        <div class="segmented" role="radiogroup" aria-label="Protocol">
          <label class={{ picked: rmProto === 'nfs' }}>
            <input type="radio" name="rm-proto" value="nfs" bind:group={rmProto} disabled={remoteSaving} />
            NFS
          </label>
          <label class={{ picked: rmProto === 'smb' }}>
            <input type="radio" name="rm-proto" value="smb" bind:group={rmProto} disabled={remoteSaving} />
            SMB
          </label>
        </div>
        <div class="mount-flow">
          <div class="well">
            <label class="field">
              From
              <input type="text" bind:value={rmSource} placeholder={rmProto === 'smb' ? '//192.0.2.50/archive' : '192.0.2.50:/srv/archive'} autocomplete="off" spellcheck="false" required disabled={remoteSaving} />
            </label>
          </div>
          <div class="arrow" aria-hidden="true">→</div>
          <div class="well">
            <label class="field">
              Mountpoint
              <input type="text" bind:value={rmPoint} autocomplete="off" spellcheck="false" required disabled={remoteSaving} />
            </label>
          </div>
        </div>
        <label class="field narrow">Name<input type="text" bind:value={rmName} autocomplete="off" required disabled={remoteSaving} /></label>
        {#if rmProto === 'smb'}
          <div class="grid-2">
            <label class="field">User name<input type="text" bind:value={rmUser} autocomplete="off" disabled={remoteSaving} /></label>
            <label class="field">Password<input type="password" bind:value={rmPass} autocomplete="new-password" disabled={remoteSaving} /></label>
          </div>
        {/if}
        <div class="form-acts">
          <button class="btn primary" type="submit" disabled={remoteSaving}>
            {remoteSaving ? 'Connecting…' : 'Connect'}
          </button>
        </div>
      </form>
    {/if}
  </section>
{/if}

<StoragePlanModal
  {plan}
  busy={executingBusy}
  error={planErr}
  onExecute={executePlan}
  operation={planOp}
  onStop={stopPlanOp}
  stopping={planOpStopping}
  onClose={() => {
    if (!executingBusy) {
      plan = null;
      planOp = null;
      planErr = '';
    }
  }}
/>

<style>
  .head { margin-bottom: 12px; align-items: center; }
  .head h1 { margin: 0; }
  .head-acts { display: flex; gap: 8px; align-items: center; }
  h2 { margin: 0; }
  .section-h { margin: 0 0 8px; font-size: 15px; font-weight: 600; }
  .flat { margin: 0; }
  .below { margin-top: 16px; }
  .disks { margin-top: 28px; }
  .panel { margin-top: 16px; }
  .narrow { max-width: 340px; }
  .form-acts { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }

  .problems { margin-bottom: 16px; }
  .looks { list-style: none; margin: 0; padding: 0; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface); }
  .looks li { display: flex; align-items: center; gap: 14px; min-height: 46px; padding: 8px 10px 8px 20px; }
  .looks li + li { border-top: 1px solid var(--hairline); }
  .looks li::before { content: ""; flex: none; width: 8px; height: 8px; border-radius: 50%; background: var(--warn); }
  .looks li.broken::before { background: var(--bad); }
  .look-text { flex: 1 1 auto; min-width: 0; overflow-wrap: anywhere; }

  /* Rows: pools and disks. The shared look is in rows.css. */
  .row-line { cursor: pointer; }
  .pool-list { --row-cols: 20px minmax(120px, 1fr) minmax(0, 1.8fr) minmax(0, 1.6fr) 250px; }
  .mount-list { --row-cols: 20px minmax(120px, 1fr) minmax(0, 3fr) 160px; }
  .disks { --row-cols: 20px minmax(160px, 1.3fr) 116px minmax(0, 2fr) 254px; }
  .group-h { margin: 16px 0 6px; font-size: 12.5px; font-weight: 500; color: var(--muted); }
  .disk-title { display: flex; align-items: baseline; gap: 8px; }
  .disk-title .model { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
  .dev { flex: none; font-family: var(--mono); font-size: 12px; font-weight: 400; color: var(--muted); }
  .disk-facts { display: grid; grid-template-columns: 68px 44px; gap: 4px; font-variant-numeric: tabular-nums; }
  .quiet .row-title { font-weight: 500; color: var(--muted); }
  .quiet .use, .quiet .disk-facts { color: var(--muted); }
  .fill { display: grid; grid-template-columns: minmax(40px, 140px) auto; align-items: center; gap: 10px; }
  .fill-text { font-size: 12.5px; color: var(--muted); font-variant-numeric: tabular-nums; white-space: nowrap; }
  .use { white-space: normal; }
  .activity { color: var(--accent); }

  .members { list-style: none; margin: 0; padding: 0; display: grid; gap: 4px; }
  .members li { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .action-form { padding-top: 14px; border-top: 1px solid var(--border); max-width: 760px; }
  .action-form h3 { margin: 0; font-size: 14px; font-weight: 600; }

  .pick-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1 1 auto; overflow-wrap: anywhere; }
  .choice .badge { flex: none; align-self: center; }
  .choice.off { opacity: 0.55; cursor: not-allowed; }

  .mount-flow { display: grid; grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr); gap: 8px; align-items: center; }
  .arrow { color: var(--muted); font-size: 18px; }
  @media (max-width: 640px), (min-width: 781px) and (max-width: 1040px) {
    .disk-facts { grid-template-columns: auto auto; justify-content: start; gap: 12px; }
    .fill { grid-template-columns: minmax(60px, 140px) auto; justify-content: start; }
    /* Facts under the name use the width the badge and button leave free above. */
    .row-line > .row-cell { grid-column: 2 / -1; }
    /* With a button, the state and the actions get a line of their own: the name needs the first one. */
    .row-line > .row-end:has(> .btn) { grid-column: 2 / -1; grid-row: auto; justify-content: flex-start; margin-top: 4px; }
    .row-end:has(> .btn) > :global(.icon-btn) { margin-left: auto; }
  }
  @media (max-width: 560px) {
    .mount-flow { grid-template-columns: minmax(0, 1fr); }
    .arrow { justify-self: center; transform: rotate(90deg); }
  }
</style>
