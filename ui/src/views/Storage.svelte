<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, fmtBytes } from '../lib/client';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { sortReplacementCandidates } from '../lib/helpers';
  import { diskHealthClass, diskHealthLabel, diskUsageLabel, fmtLastScrub, fmtPowerOn } from '../lib/disks';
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
    layoutDiskRequirement,
    memberSelectionId,
    mountedBranchSuggestions,
    poolActions,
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
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import StoragePlanModal from '../components/StoragePlanModal.svelte';
  import StorageOperations from '../components/StorageOperations.svelte';
  import PlacementPreview from '../components/PlacementPreview.svelte';
  import PlacementFolders from '../components/PlacementFolders.svelte';
  import SnapRAIDReplaceForm from '../components/SnapRAIDReplaceForm.svelte';
  import MergerFSBranchesEditor from '../components/MergerFSBranchesEditor.svelte';
  import { activityLabel } from '../lib/storageOps';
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
  let anyRunning = $derived(operations.some((o) => o.status === 'running') || planOp?.status === 'running');
  let err = $state('');
  let msg = $state('');

  // Busy flags to prevent double submits
  let loading = $state(false);
  let planningBusy = $state(false);
  let executingBusy = $state(false);
  let remoteSaving = $state(false);
  let remoteDeletingId = $state('');

  let isReadOnly = $derived(readOnly || isReadOnlySession(session));
  let allDisks = $derived<Disk[]>(report?.disks ?? []);
  let allPools = $derived<Pool[]>(report?.pools ?? []);
  let availableDisks = $derived<Disk[]>(allDisks.filter((d) => d.available));

  // Create Pool panel state
  let createOpen = $state(false);
  let createPoolName = $state('archive');
  let createKind = $state<CreatePoolKind>('zfs');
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

  function memberBadgeClass(state: string): string {
    const s = (state || '').toLowerCase();
    if (s === 'faulted' || s === 'offline' || s === 'unavail' || s === 'removed') return 'bad';
    if (s === 'degraded') return 'warn';
    if (s === 'online') return 'ok';
    return '';
  }

  function diskOptionLabel(d: Disk): string {
    const parts = [`${d.name} (${d.path}) — ${fmtBytes(d.sizeBytes)}`];
    if (d.model) parts.push(d.model);
    if (d.serial) parts.push(`S/N ${d.serial}`);
    return `${parts.join(' · ')} [${diskHealthLabel(d)}]`;
  }

  function reconcileStateWithReport(next: Report) {
    const nextDisks = next.disks ?? [];
    const nextPools = next.pools ?? [];
    const availPaths = nextDisks.filter((d) => d.available).map((d) => d.path);

    selectedDevs = pruneSelectedPaths(selectedDevs, availPaths);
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
        msg = `Closed action panel because pool "${goneName}" is no longer present.`;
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

  async function load(silent = false) {
    if (loading && silent) return;
    loading = true;
    if (!silent) err = '';
    try {
      const [stRes, , rmRes, sessRes] = await Promise.all([
        api.GET('/api/v1/storage'),
        loadOperations(),
        api.GET('/api/v1/remotes'),
        session ? Promise.resolve({ data: session, error: undefined }) : api.GET('/api/v1/session'),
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
    }
  }

  async function loadOperations() {
    const res = await api.GET('/api/v1/storage/operations');
    if (!res.data) return;
    const before = new Map(operations.map((o) => [o.id, o.status]));
    operations = res.data.operations ?? [];
    if (planOp) {
      const one = await api.GET('/api/v1/storage/operations/{id}', { params: { path: { id: planOp.id } } });
      if (one.data && planOp && one.data.id === planOp.id) planOp = one.data;
    }
    // An operation that just ended changed the disks or pools.
    if (operations.some((o) => before.get(o.id) === 'running' && o.status !== 'running')) {
      void load(true);
    }
  }

  $effect(() => {
    if (!anyRunning) return;
    const timer = setInterval(() => void loadOperations(), 2000);
    return () => clearInterval(timer);
  });

  async function stopPlanOp() {
    if (!planOp || planOpStopping) return;
    planOpStopping = true;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', { params: { path: { id: planOp.id } } });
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
      const failed = snapRAIDRecoveryAssessment(pool).degradedDataMembers;
      actionReplacePairs = (failed.length ? failed.slice(0, 2) : ['']).map(member => ({ member, device: '' }));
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
      const res = await api.POST('/api/v1/storage/plan', { body: built.body });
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
    const ok = await requestPlan(
      createKind === 'mergerfs'
        ? {
            action: 'create_pool',
            kind: 'mergerfs',
            pool: createPoolName,
            branches: createBranches.map((b) => b.trim()).filter(Boolean),
            mountpoint: createMountpoint.trim(),
          }
        : {
            action: 'create_pool',
            kind: createKind,
            pool: createPoolName,
            layout: createLayouts.length > 0 ? createLayout : undefined,
            devices: selectedDevs,
            parityDevices: createKind === 'snapraid' ? createParityDevs : undefined,
            filesystem: createUsesFs ? createFs : undefined,
            mountpoint: createMountpoint.trim() || undefined,
          },
    );
    if (ok) {
      createOpen = false;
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
      });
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
      });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        msg = `Mounted ${rmSource.trim()} at ${rmPoint.trim()}.`;
        toast.ok(msg);
        rmPass = '';
        clearDirty('storage-remote-mount');
        await load(false);
      }
    } finally {
      remoteSaving = false;
    }
  }

  async function deleteRemoteMount(m: RemoteMount) {
    if (!m.id || isReadOnly || remoteDeletingId) return;
    const ok = await confirmAction({
      title: `Remove remote mount "${m.name}"?`,
      message: `Unmount ${m.mountpoint} (${m.source}) and remove its saved configuration?`,
      confirmLabel: 'Remove Mount',
      danger: true,
    });
    if (!ok) return;
    remoteDeletingId = m.id;
    try {
      const res = await api.DELETE('/api/v1/remotes/{id}', { params: { path: { id: m.id } } });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        toast.ok(`Removed remote mount "${m.name}".`);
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

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Storage & Mounts</h1>
  <button class="btn sm" type="button" disabled={loading} onclick={() => load(false)}>
    {loading ? 'Rescanning…' : 'Rescan'}
  </button>
</div>

{#if isReadOnly}
  <div class="notice" role="status">
    Read-only viewer session: storage planning, pool changes, disk wipes, and remote mount edits are disabled.
  </div>
{/if}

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
    Remote Mounts ({mounts.length})
  </button>
</div>

{#if err}<div class="notice bad" role="alert">{err}</div>{/if}
{#if msg}<div class="notice ok" role="status">{msg}</div>{/if}

{#if subtab === 'pools'}
  {#if (report?.problems ?? []).length > 0}
    <div class="notice bad" role="alert">
      <strong>Storage problems detected</strong>
      <ul class="problem-list">
        {#each report?.problems ?? [] as prob}
          <li>{prob}</li>
        {/each}
      </ul>
    </div>
  {/if}

  <StorageOperations {operations} readOnly={isReadOnly} onChanged={() => void loadOperations()} />

  {#if !isReadOnly && importOpen}
    <form class="card stack action-panel" onsubmit={submitImportPool} use:trackDirty={{ id: 'storage-import-pool', label: 'the pool import' }}>
      <div class="between">
        <div>
          <h2 style="margin: 0 0 2px;">Import ZFS Pool</h2>
          <div class="muted" style="font-size: 12.5px;">
            Enter the name of an exported ZFS pool present on this machine's disks. Diskyard will verify it is importable and show a confirmation plan first.
          </div>
        </div>
        <button class="btn sm" type="button" onclick={() => (importOpen = false)}>Close</button>
      </div>
      <div class="row" style="align-items: flex-end;">
        <label class="field" style="flex: 1 1 220px; max-width: 340px;">
          ZFS Pool Name
          <input
            type="text"
            bind:value={importPoolName}
            placeholder="e.g. tank"
            autocomplete="off"
            spellcheck="false"
            required
            disabled={planningBusy}
          />
        </label>
        <div class="row">
          <button class="btn primary" type="submit" disabled={planningBusy || !importPoolName.trim()}>
            {planningBusy ? 'Planning…' : 'Plan Import'}
          </button>
          <button class="btn" type="button" disabled={planningBusy} onclick={() => (importOpen = false)}>Cancel</button>
        </div>
      </div>
    </form>
  {/if}

  {#if !isReadOnly && activePoolAction}
    {@const { action, pool } = activePoolAction}
    <form class="card stack action-panel" onsubmit={submitPoolAction} use:trackDirty={{ id: 'storage-pool-action', label: 'the pool action', onDiscard: () => { activePoolAction = null; } }}>
      <div class="between">
        <div>
          <h2 style="margin: 0 0 2px;">
            {#if action === 'add_disk'}
              {#if pool.kind === 'mergerfs'}
                Add Branch or Disk — {pool.name} (mergerfs)
              {:else}
                Add Disk(s) — {pool.name} ({pool.kind.toUpperCase()})
              {/if}
            {:else if action === 'attach_disk'}
              Attach Disk — {pool.name} (ZFS)
            {:else if action === 'replace_disk'}
              {#if pool.kind === 'snapraid'}
                Replace Data Disk(s) — {pool.name} (SnapRAID)
              {:else}
                Replace Disk — {pool.name} ({pool.kind.toUpperCase()})
              {/if}
            {:else if action === 'readd_disk'}
              Re-add Former Member — {pool.name} (MDADM)
            {:else if action === 'remove_disk'}
              Remove Branch — {pool.name} (mergerfs)
            {:else if action === 'fix_array'}
              Fix Array — {pool.name} (SnapRAID)
            {/if}
          </h2>
          <div class="muted" style="font-size: 12.5px;">
            {#if action === 'add_disk'}
              {#if pool.kind === 'zfs'}
                Choose a new vdev layout and blank physical disk(s) to expand this ZFS pool.
              {:else if pool.kind === 'mdadm'}
                Add one blank disk to rebuild a degraded array, grow the array, or attach as a hot spare.
              {:else if pool.kind === 'snapraid'}
                Format one blank disk and join it into this SnapRAID array.
              {:else if pool.kind === 'mergerfs'}
                Attach an already-mounted folder without formatting, or format one blank physical disk and join it into this mergerfs pool.
              {:else}
                Select one or more blank physical disks to add to {pool.name}.
              {/if}
            {:else if action === 'attach_disk'}
              Attach a blank disk to mirror an existing leaf disk, or expand a raidz vdev (OpenZFS 2.3+).
            {:else if action === 'replace_disk'}
              {#if pool.kind === 'snapraid'}
                Replace one or two SnapRAID data disks by explicitly pairing each data member with its blank replacement disk, then rebuild from parity.
              {:else}
                Choose the exact member to replace (unhealthy members listed first) and a blank replacement disk.
              {/if}
            {:else if action === 'readd_disk'}
              Re-add a former mdadm member that still carries this array's RAID superblock (faster than a full rebuild with a bitmap).
            {:else if action === 'remove_disk'}
              Remove a branch folder from the mergerfs union. Files stay intact on the underlying disk.
            {:else if action === 'fix_array'}
              Repair bad blocks found by the last scrub, or rebuild missing/damaged files on one SnapRAID data disk from parity.
            {/if}
          </div>
        </div>
        <button class="btn sm" type="button" onclick={closePoolAction}>Close</button>
      </div>

      {#if action === 'add_disk'}
        {#if pool.kind === 'mergerfs'}
          <div class="grid-2">
            <label class="disk-pick-row {actionMergerfsAddMode === 'branch' ? 'selected' : ''}">
              <input
                type="radio"
                name="mergerfs-add-mode"
                value="branch"
                bind:group={actionMergerfsAddMode}
                disabled={planningBusy}
              />
              <div>
                <strong>Attach existing mounted folder</strong>
                <div class="muted" style="font-size: 12px;">Adds a mounted branch path without formatting or erasing data.</div>
              </div>
            </label>
            <label class="disk-pick-row {actionMergerfsAddMode === 'disk' ? 'selected' : ''}">
              <input
                type="radio"
                name="mergerfs-add-mode"
                value="disk"
                bind:group={actionMergerfsAddMode}
                disabled={planningBusy}
              />
              <div>
                <strong>Format a blank physical disk</strong>
                <div class="muted" style="font-size: 12px;">Formats a new disk, mounts it, and joins it as a branch.</div>
              </div>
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
          <div class="grid-2">
            {#if actionLayouts.length > 0}
              <label class="field">
                {pool.kind === 'mdadm' ? 'Mode' : 'Vdev Layout'}
                <select bind:value={actionLayout} disabled={planningBusy}>
                  {#each actionLayouts as l}
                    <option value={l}>{l}</option>
                  {/each}
                </select>
              </label>
            {/if}
            {#if actionUsesFs}
              <label class="field">
                Filesystem
                <select bind:value={actionFs} disabled={planningBusy}>
                  {#each STORAGE_FILESYSTEMS as fs}
                    <option value={fs}>{fs}</option>
                  {/each}
                </select>
              </label>
            {/if}
          </div>

          {#if availableDisks.length === 0}
            <div class="notice bad" style="margin: 0;">
              No blank physical disks available. Wipe an unused disk first or attach a new disk.
            </div>
          {:else if actionDiskReq.max === 1}
            <label class="field">
              Blank Physical Disk
              <select
                value={actionDevs[0] ?? ''}
                onchange={(e) => {
                  const v = (e.currentTarget as HTMLSelectElement).value;
                  actionDevs = v ? [v] : [];
                }}
                disabled={planningBusy}
                required
              >
                {#each availableDisks as d}
                  <option value={d.path}>{diskOptionLabel(d)}</option>
                {/each}
              </select>
            </label>
          {:else}
            <div class="stack" style="gap: 8px;">
              <div class="muted" style="font-size: 12.5px; font-weight: 600;">
                Select Blank Disks ({actionDevs.length} selected; minimum {actionDiskReq.min})
              </div>
              <div class="disk-checklist">
                {#each availableDisks as d}
                  <label class="disk-pick-row {actionDevs.includes(d.path) ? 'selected' : ''}">
                    <input
                      type="checkbox"
                      checked={actionDevs.includes(d.path)}
                      onchange={() => toggleActionDev(d.path)}
                      disabled={planningBusy}
                    />
                    <span>{diskOptionLabel(d)}</span>
                  </label>
                {/each}
              </div>
            </div>
          {/if}
        {/if}
      {:else if action === 'attach_disk'}
        <div class="stack" style="gap: 8px;">
          <div class="between">
            <span class="muted" style="font-size: 12.5px; font-weight: 600;">1. Target Member or RAIDZ Vdev</span>
            <label class="check" style="font-size: 12.5px;">
              <input type="checkbox" bind:checked={actionUseCustomTarget} disabled={planningBusy} />
              Enter raidz vdev name (e.g. <code>raidz1-0</code>)
            </label>
          </div>
          {#if actionUseCustomTarget}
            <label class="field">
              Target Member / RAIDZ Vdev
              <input
                type="text"
                bind:value={actionCustomTarget}
                placeholder="raidz1-0"
                autocomplete="off"
                spellcheck="false"
                disabled={planningBusy}
                required
              />
            </label>
          {:else}
            {#each actionMemberCandidates as m}
              {@const id = memberId(m)}
              <label class="disk-pick-row {actionTargetMember === id ? 'selected' : ''}">
                <input
                  type="radio"
                  name="attach-target-member"
                  value={id}
                  bind:group={actionTargetMember}
                  disabled={planningBusy}
                  required
                />
                <strong>{m.name}</strong>
                {#if m.path && m.path !== m.name}<code class="muted">{m.path}</code>{/if}
                <span class="badge {memberBadgeClass(m.state)}">{m.state || 'unknown'}</span>
              </label>
            {/each}
          {/if}
        </div>

        <div class="stack" style="gap: 8px;">
          <div class="muted" style="font-size: 12.5px; font-weight: 600;">2. Blank Disk to Attach</div>
          {#if availableDisks.length === 0}
            <div class="notice bad" style="margin: 0;">
              No blank physical disks available. Attach a spare disk or wipe an unused disk first.
            </div>
          {:else}
            <label class="field">
              Available Disk
              <select
                value={actionDevs[0] ?? ''}
                onchange={(e) => {
                  const v = (e.currentTarget as HTMLSelectElement).value;
                  actionDevs = v ? [v] : [];
                }}
                disabled={planningBusy}
                required
              >
                {#each availableDisks as d}
                  <option value={d.path}>{diskOptionLabel(d)}</option>
                {/each}
              </select>
            </label>
          {/if}
        </div>
      {:else if action === 'replace_disk'}
        {#if pool.kind === 'snapraid'}
          <SnapRAIDReplaceForm
            {pool}
            dataMembers={actionMemberCandidates}
            {availableDisks}
            bind:pairs={actionReplacePairs}
            bind:filesystem={actionFs}
            disabled={planningBusy}
            diskLabel={diskOptionLabel}
          />
        {:else}
          <div class="stack" style="gap: 8px;">
            <div class="between">
              <span class="muted" style="font-size: 12.5px; font-weight: 600;">1. Member to Replace</span>
              {#if pool.kind === 'btrfs' || pool.kind === 'mdadm'}
                <label class="check" style="font-size: 12.5px;">
                  <input type="checkbox" bind:checked={actionUseCustomTarget} disabled={planningBusy} />
                  {pool.kind === 'btrfs' ? 'Enter missing devid' : 'Enter removed device path'}
                </label>
              {/if}
            </div>
            {#if actionUseCustomTarget}
              <label class="field">
                {pool.kind === 'btrfs' ? 'Missing Btrfs devid (number)' : 'Removed member path (/dev/...)'}
                <input
                  type="text"
                  bind:value={actionCustomTarget}
                  placeholder={pool.kind === 'btrfs' ? 'e.g. 2' : 'e.g. /dev/sdb'}
                  autocomplete="off"
                  spellcheck="false"
                  disabled={planningBusy}
                  required
                />
              </label>
            {:else}
              {#each actionMemberCandidates as m}
                {@const id = memberSelectionId(pool.kind, m)}
                {@const totalErrs = (m.readErr ?? 0) + (m.writeErr ?? 0) + (m.cksumErr ?? 0)}
                <label class="disk-pick-row {actionTargetMember === id ? 'selected' : ''}">
                  <input
                    type="radio"
                    name="replace-target-member"
                    value={id}
                    bind:group={actionTargetMember}
                    disabled={planningBusy}
                    required
                  />
                  <strong>{m.name}</strong>
                  {#if m.path && m.path !== m.name}<code class="muted">{m.path}</code>{/if}
                  <span class="badge {memberBadgeClass(m.state)}">{m.state || 'unknown'}</span>
                  {#if totalErrs > 0}
                    <span class="badge bad">R:{m.readErr} W:{m.writeErr} C:{m.cksumErr}</span>
                  {/if}
                </label>
              {/each}
            {/if}
          </div>

          <div class="stack" style="gap: 8px;">
            <div class="muted" style="font-size: 12.5px; font-weight: 600;">2. Replacement Physical Disk</div>
            {#if availableDisks.length === 0}
              <div class="notice bad" style="margin: 0;">
                No blank physical disks available. Attach a spare disk or wipe an unused disk before planning a replacement.
              </div>
            {:else}
              <label class="field">
                Available Disk
                <select
                  value={actionDevs[0] ?? ''}
                  onchange={(e) => {
                    const v = (e.currentTarget as HTMLSelectElement).value;
                    actionDevs = v ? [v] : [];
                  }}
                  disabled={planningBusy}
                  required
                >
                  {#each availableDisks as d}
                    <option value={d.path}>{diskOptionLabel(d)}</option>
                  {/each}
                </select>
              </label>
            {/if}
          </div>

          {#if actionUsesFs}
            <label class="field" style="max-width: 240px;">
              Filesystem for Replacement Data Disk
              <select bind:value={actionFs} disabled={planningBusy}>
                {#each STORAGE_FILESYSTEMS as fs}
                  <option value={fs}>{fs}</option>
                {/each}
              </select>
            </label>
          {/if}
        {/if}
      {:else if action === 'readd_disk'}
        <div class="stack" style="gap: 8px;">
          <div class="between">
            <span class="muted" style="font-size: 12.5px; font-weight: 600;">Former Member Device</span>
            <label class="check" style="font-size: 12.5px;">
              <input type="checkbox" bind:checked={actionUseCustomDev} disabled={planningBusy} />
              Enter device/partition path manually
            </label>
          </div>
          {#if actionUseCustomDev || readdCandidates.length === 0}
            <label class="field">
              Device or Partition Path
              <input
                type="text"
                bind:value={actionCustomDev}
                placeholder="/dev/sdb or /dev/sdb1"
                autocomplete="off"
                spellcheck="false"
                disabled={planningBusy}
                required
              />
            </label>
          {:else}
            <label class="field">
              Candidate Physical Disk
              <select
                value={actionDevs[0] ?? ''}
                onchange={(e) => {
                  const v = (e.currentTarget as HTMLSelectElement).value;
                  actionDevs = v ? [v] : [];
                }}
                disabled={planningBusy}
                required
              >
                {#each readdCandidates as d}
                  <option value={d.path}>
                    {diskOptionLabel(d)}{d.inUseBy ? ` (${d.inUseBy})` : ''}
                  </option>
                {/each}
              </select>
            </label>
          {/if}
        </div>
      {:else if action === 'remove_disk'}
        <div class="stack" style="gap: 8px;">
          <div class="muted" style="font-size: 12.5px; font-weight: 600;">Branch Folder to Remove</div>
          {#each actionMemberCandidates as m}
            {@const id = memberId(m)}
            <label class="disk-pick-row {actionTargetMember === id ? 'selected' : ''}">
              <input
                type="radio"
                name="remove-branch"
                value={id}
                bind:group={actionTargetMember}
                disabled={planningBusy}
                required
              />
              <code>{id}</code>
              {#if m.name && m.name !== id}<span class="muted">({m.name})</span>{/if}
              <span class="badge {memberBadgeClass(m.state)}">{m.state || 'unknown'}</span>
            </label>
          {/each}
        </div>
      {:else if action === 'fix_array'}
        <div class="stack" style="gap: 8px;">
          <label class="disk-pick-row {actionFixScope === 'bad' ? 'selected' : ''}">
            <input type="radio" name="fix-scope" value="bad" bind:group={actionFixScope} disabled={planningBusy} />
            <div>
              <strong>Repair bad blocks from last scrub</strong>
              <div class="muted" style="font-size: 12px;">Runs <code>snapraid -e fix</code> and re-scrubs repaired blocks.</div>
            </div>
          </label>
          {#if actionMemberCandidates.length > 0}
            <label class="disk-pick-row {actionFixScope === 'disk' ? 'selected' : ''}">
              <input type="radio" name="fix-scope" value="disk" bind:group={actionFixScope} disabled={planningBusy} />
              <div>
                <strong>Rebuild a specific data disk from parity</strong>
                <div class="muted" style="font-size: 12px;">Runs <code>snapraid fix -d &lt;disk&gt;</code> and checks rebuilt files.</div>
              </div>
            </label>
          {/if}
          {#if actionFixScope === 'disk'}
            <label class="field" style="max-width: 340px;">
              SnapRAID Data Disk
              <select bind:value={actionTargetMember} disabled={planningBusy} required>
                {#each actionMemberCandidates as m}
                  <option value={m.name}>{m.name}{m.path ? ` (${m.path})` : ''} [{m.state}]</option>
                {/each}
              </select>
            </label>
          {/if}
        </div>
      {/if}

      <div class="row">
        <button
          class="btn {action === 'remove_disk' ||
          action === 'fix_array' ||
          (action === 'add_disk' && pool.kind === 'mergerfs' && actionMergerfsAddMode === 'branch')
            ? 'primary'
            : 'danger'}"
          type="submit"
          disabled={planningBusy ||
            (action === 'add_disk' && pool.kind === 'mergerfs' && actionMergerfsAddMode === 'branch'
              ? !actionAddBranches[0]?.trim()
              : action === 'replace_disk' && pool.kind === 'snapraid'
                ? !snapReplaceReady
                : (action === 'add_disk' || action === 'attach_disk' || action === 'replace_disk') &&
                  (availableDisks.length === 0 || actionDevs.length < actionDiskReq.min))}
        >
          {planningBusy ? 'Generating Plan…' : 'Preview Plan'}
        </button>
        <button class="btn" type="button" disabled={planningBusy} onclick={closePoolAction}>
          Cancel
        </button>
      </div>
    </form>
  {/if}

  {#if report}
    <div class="stack">
      <div class="card">
        <div class="between" style="margin-bottom: 10px;">
          <h2 style="margin: 0;">Pools & Arrays</h2>
          {#if !isReadOnly}
            <button
              class="btn sm"
              type="button"
              disabled={planningBusy}
              onclick={async () => {
                if (await closePoolAction()) importOpen = !importOpen;
              }}
            >
              {importOpen ? 'Close Import' : 'Import ZFS Pool'}
            </button>
          {/if}
        </div>
        <div class="table-wrap">
          <table class="cards">
            <thead>
              <tr>
                <th>Pool</th>
                <th>Kind</th>
                <th>Layout</th>
                <th>Usage</th>
                <th>State</th>
                <th>Last scrub</th>
                {#if !isReadOnly}<th>Actions</th>{/if}
              </tr>
            </thead>
            <tbody>
              {#each allPools as p}
                {@const act = poolActions(p)}
                <tr>
                  <td>
                    <strong>{p.name}</strong>
                    <div class="muted" style="font-size: 12px;">
                      {#if p.mountpoint}<code>{p.mountpoint}</code> · {/if}{(p.members ?? []).map((m) => m.name).join(', ') || 'no members listed'}
                    </div>
                  </td>
                  <td data-label="Kind">{p.kind.toUpperCase()}</td>
                  <td data-label="Layout">{p.layout || '—'}</td>
                  <td data-label="Usage">{fmtBytes(p.usedBytes)} / {fmtBytes(p.sizeBytes)}</td>
                  <td data-label="State">
                    <span class="badge {p.state === 'online' ? 'ok' : p.state === 'degraded' || p.state === 'scrubbing' ? 'warn' : 'bad'}">
                      {p.state}
                    </span>
                    {#if p.activity}
                      <div class="pool-activity">{activityLabel(p.activity)}</div>
                    {/if}
                  </td>
                  <td data-label="Last scrub" style="font-size: 12.5px;">{fmtLastScrub(p.lastScrub)}</td>
                  {#if !isReadOnly}
                    <td class="actions">
                      <div class="pool-actions">
                        {#if act.canSync}
                          <button
                            class="btn primary sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => requestPlan({ action: 'sync_array', kind: 'snapraid', pool: p.name })}
                          >
                            Sync
                          </button>
                        {/if}
                        {#if act.canScrub}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() =>
                              requestPlan({
                                action: 'scrub_pool',
                                kind: p.kind as StorageKind,
                                pool: p.name,
                                mountpoint: p.kind === 'btrfs' ? p.mountpoint || undefined : undefined,
                              })}
                          >
                            Scrub
                          </button>
                        {/if}
                        {#if act.canFix}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('fix_array', p)}
                          >
                            Fix
                          </button>
                        {/if}
                        {#if act.canAddDisk}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('add_disk', p)}
                          >
                            Add Disk
                          </button>
                        {/if}
                        {#if act.canAttachDisk}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('attach_disk', p)}
                          >
                            Attach
                          </button>
                        {/if}
                        {#if act.canReplaceDisk}
                          <button
                            class="btn warn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('replace_disk', p)}
                          >
                            Replace
                          </button>
                        {/if}
                        {#if act.canReaddDisk}
                          <button
                            class="btn warn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('readd_disk', p)}
                          >
                            Re-add
                          </button>
                        {/if}
                        {#if act.canRemoveBranch}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => openPoolAction('remove_disk', p)}
                          >
                            Remove Branch
                          </button>
                        {/if}
                        {#if act.canExport}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() => requestPlan({ action: 'export_pool', kind: 'zfs', pool: p.name })}
                          >
                            Export
                          </button>
                        {/if}
                        {#if act.canDestroy}
                          <button
                            class="btn {act.destroyIsDanger ? 'danger' : ''} sm"
                            type="button"
                            disabled={planningBusy}
                            onclick={() =>
                              requestPlan({
                                action: 'destroy_pool',
                                kind: p.kind as StorageKind,
                                pool: p.name,
                              })}
                          >
                            {act.destroyLabel}
                          </button>
                        {/if}
                      </div>
                    </td>
                  {/if}
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>

      <div class="card stack">
        <div class="between">
          <div>
            <h2 style="margin: 0;">Physical Disks</h2>
            {#if !isReadOnly && selectedDevs.length > 0 && !createOpen}
              <div class="muted" style="font-size: 12px;">
                {selectedDevs.length} blank {selectedDevs.length === 1 ? 'disk' : 'disks'} selected for a new pool.
              </div>
            {/if}
          </div>
          {#if !isReadOnly}
            <div class="row">
              <button
                class="btn {createOpen ? '' : 'primary'} sm"
                type="button"
                disabled={planningBusy}
                onclick={() => (createOpen = !createOpen)}
              >
                {createOpen
                  ? 'Hide Create Pool'
                  : selectedDevs.length > 0
                    ? `Create Pool (${selectedDevs.length})`
                    : 'Create Pool'}
              </button>
            </div>
          {/if}
        </div>

        {#if !isReadOnly && createOpen}
          <form class="create-panel stack" onsubmit={submitCreatePool} use:trackDirty={{ id: 'storage-create-pool', label: 'the new pool' }}>
            <div class="grid-create">
              <label class="field">
                Pool / Array Name
                <input
                  type="text"
                  bind:value={createPoolName}
                  placeholder={createKind === 'mdadm' ? 'md0' : 'archive'}
                  autocomplete="off"
                  spellcheck="false"
                  disabled={planningBusy}
                  required
                />
              </label>
              <label class="field">
                Backend
                <select
                  value={createKind}
                  onchange={(e) => onCreateKindChange((e.currentTarget as HTMLSelectElement).value as CreatePoolKind)}
                  disabled={planningBusy}
                >
                  {#each CREATE_POOL_KINDS as k}
                    <option value={k}>
                      {k === 'zfs'
                        ? 'ZFS'
                        : k === 'btrfs'
                          ? 'Btrfs'
                          : k === 'mdadm'
                            ? 'mdadm'
                            : k === 'lvm'
                              ? 'LVM'
                              : k === 'snapraid'
                                ? 'SnapRAID + mergerfs'
                                : 'mergerfs (existing folders)'}
                    </option>
                  {/each}
                </select>
              </label>
              {#if createLayouts.length > 0}
                <label class="field">
                  Layout
                  <select bind:value={createLayout} disabled={planningBusy}>
                    {#each createLayouts as l}
                      <option value={l}>{l}</option>
                    {/each}
                  </select>
                </label>
              {/if}
              {#if createUsesFs}
                <label class="field">
                  Filesystem
                  <select bind:value={createFs} disabled={planningBusy}>
                    {#each STORAGE_FILESYSTEMS as fs}
                      <option value={fs}>{fs}</option>
                    {/each}
                  </select>
                </label>
              {/if}
              <label class="field">
                {createKind === 'mergerfs' ? 'Mountpoint' : 'Mountpoint (optional)'}
                <input
                  type="text"
                  bind:value={createMountpoint}
                  placeholder={defaultMountpointFor(createKind, createPoolName)}
                  autocomplete="off"
                  spellcheck="false"
                  disabled={planningBusy}
                  required={createKind === 'mergerfs'}
                />
              </label>
            </div>

            {#if createKind === 'mdadm'}
              <div class="muted" style="font-size: 12px;">
                mdadm arrays must be named <code>md0</code>–<code>md9999</code>.
              </div>
            {/if}

            {#if createKind === 'mergerfs'}
              <MergerFSBranchesEditor
                mode="multi"
                bind:branches={createBranches}
                suggestions={createBranchSuggestions}
                disabled={planningBusy}
              />
            {:else if availableDisks.length === 0}
              <div class="notice bad" style="margin: 0;">
                No blank physical disks available. Wipe an unused disk below before creating a pool.
              </div>
            {:else}
              <div class="stack" style="gap: 8px;">
                <div class="muted" style="font-size: 12.5px; font-weight: 600;">
                  {createKind === 'snapraid' ? 'Data Disks' : 'Target Disks'} ({selectedDevs.length} selected;
                  {#if createReq.exact !== undefined}
                    exactly {createReq.exact} required
                  {:else}
                    minimum {createReq.min}
                  {/if})
                </div>
                <div class="disk-checklist">
                  {#each availableDisks as d}
                    <label class="disk-pick-row {selectedDevs.includes(d.path) ? 'selected' : ''}">
                      <input
                        type="checkbox"
                        checked={selectedDevs.includes(d.path)}
                        onchange={() => toggleCreateDataDev(d.path)}
                        disabled={planningBusy}
                      />
                      <span>{diskOptionLabel(d)}</span>
                    </label>
                  {/each}
                </div>
              </div>

              {#if createKind === 'snapraid'}
                <div class="stack" style="gap: 8px;">
                  <div class="muted" style="font-size: 12.5px; font-weight: 600;">
                    Parity Disks ({createParityDevs.length} selected; 1–6 required, each at least as large as the largest data disk)
                  </div>
                  <div class="disk-checklist">
                    {#each availableDisks as d}
                      {@const usedAsData = selectedDevs.includes(d.path)}
                      <label class="disk-pick-row {createParityDevs.includes(d.path) ? 'selected' : ''} {usedAsData ? 'disabled-row' : ''}">
                        <input
                          type="checkbox"
                          checked={createParityDevs.includes(d.path)}
                          onchange={() => toggleCreateParityDev(d.path)}
                          disabled={planningBusy || usedAsData}
                        />
                        <span>
                          {diskOptionLabel(d)}{usedAsData ? ' — selected as data' : ''}
                        </span>
                      </label>
                    {/each}
                  </div>
                </div>
              {/if}
            {/if}

            <div class="row">
              <button
                class="btn primary"
                type="submit"
                disabled={planningBusy ||
                  (createKind === 'mergerfs'
                    ? !createPoolName.trim() || !createMountpoint.trim() || !createHasBranches
                    : availableDisks.length === 0 ||
                      selectedDevs.length < createReq.min ||
                      (createReq.exact !== undefined && selectedDevs.length !== createReq.exact) ||
                      (createKind === 'snapraid' && (createParityDevs.length < 1 || createParityDevs.length > 6)))}
              >
                {planningBusy ? 'Generating Plan…' : 'Preview Create Pool Plan'}
              </button>
              <button class="btn" type="button" disabled={planningBusy} onclick={() => (createOpen = false)}>
                Cancel
              </button>
            </div>
          </form>
        {/if}

        <div class="table-wrap">
          <table class="cards">
            <thead>
              <tr>
                {#if !isReadOnly}<th></th>{/if}
                <th>Device</th>
                <th>Model</th>
                <th>Size</th>
                <th>Temp</th>
                <th>Powered on</th>
                <th>Health</th>
                <th>Usage</th>
                {#if !isReadOnly}<th></th>{/if}
              </tr>
            </thead>
            <tbody>
              {#each allDisks as d}
                {@const wipeable = !isReadOnly && canWipeDisk(d, allPools)}
                <tr>
                  {#if !isReadOnly}
                    <td class="pick">
                      {#if d.available}
                        <input
                          type="checkbox"
                          aria-label={`Select ${d.name} for new pool`}
                          checked={selectedDevs.includes(d.path)}
                          onchange={() => toggleCreateDataDev(d.path)}
                          disabled={planningBusy}
                        />
                      {/if}
                    </td>
                  {/if}
                  <td>
                    <strong>{d.name}</strong>
                    <div class="muted" style="font-size: 12px;"><code>{d.path}</code></div>
                    {#if d.byId}<div class="muted" style="font-size: 12px; overflow-wrap: anywhere;"><code>{d.byId}</code></div>{/if}
                  </td>
                  <td data-label="Model">
                    {d.model || '—'}
                    {#if d.serial}<div class="muted" style="font-size: 12px;">S/N {d.serial}</div>{/if}
                  </td>
                  <td data-label="Size">{fmtBytes(d.sizeBytes)}</td>
                  <td data-label="Temp">{d.tempC != null ? `${d.tempC}°C` : '—'}</td>
                  <td data-label="Powered on">{fmtPowerOn(d.powerHours)}</td>
                  <td data-label="Health">
                    <span class="badge {diskHealthClass(d.health)}">{diskHealthLabel(d)}</span>
                    {#if d.healthNote}<div class="muted" style="font-size: 12px;">{d.healthNote}</div>{/if}
                    {#if d.lastSelfTest}<div class="muted" style="font-size: 12px;">Last self-test: {d.lastSelfTest}</div>{/if}
                  </td>
                  <td data-label="Usage">{diskUsageLabel(d)}</td>
                  {#if !isReadOnly}
                    <td class="actions">
                      {#if wipeable}
                        <button
                          class="btn danger sm"
                          type="button"
                          disabled={planningBusy}
                          onclick={() => requestPlan({ action: 'wipe_disk', kind: 'disk', devices: [d.path] })}
                        >
                          Wipe
                        </button>
                      {/if}
                    </td>
                  {/if}
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>

      {#if !isReadOnly}
        <PlacementPreview />
      {/if}
    </div>
  {/if}
{:else if subtab === 'folders'}
  <PlacementFolders readOnly={isReadOnly} />
{:else}
  <div class={isReadOnly ? 'stack' : 'grid-2'}>
    <div class="card">
      <h2>Mounted Remote Folders</h2>
      <div class="table-wrap">
        <table class="cards">
          <thead>
            <tr>
              <th>Name</th>
              <th>Source</th>
              <th>Mountpoint</th>
              <th>Status</th>
              {#if !isReadOnly}<th></th>{/if}
            </tr>
          </thead>
          <tbody>
            {#each mounts as m}
              <tr>
                <td><strong>{m.name}</strong></td>
                <td data-label="Source"><code>{m.source}</code></td>
                <td data-label="Mountpoint"><code>{m.mountpoint}</code></td>
                <td data-label="Status">
                  <span class="badge {m.mounted ? 'ok' : 'bad'}">
                    {m.status || (m.mounted ? 'mounted' : 'disconnected')}
                  </span>
                </td>
                {#if !isReadOnly}
                  <td class="actions">
                    <button
                      class="btn danger sm"
                      type="button"
                      disabled={remoteDeletingId === m.id}
                      onclick={() => deleteRemoteMount(m)}
                    >
                      {remoteDeletingId === m.id ? 'Removing…' : 'Remove'}
                    </button>
                  </td>
                {/if}
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </div>
    {#if !isReadOnly}
      <form class="card stack" onsubmit={addRemoteMount} use:trackDirty={{ id: 'storage-remote-mount', label: 'the remote mount' }}>
        <h2>Mount SMB / NFS Folder</h2>
        <label class="field">Name<input type="text" bind:value={rmName} required disabled={remoteSaving} /></label>
        <label class="field">
          Protocol
          <select bind:value={rmProto} disabled={remoteSaving}>
            <option value="nfs">NFS</option>
            <option value="smb">SMB / CIFS</option>
          </select>
        </label>
        <label class="field">Remote Source<input type="text" bind:value={rmSource} required disabled={remoteSaving} /></label>
        <label class="field">Local Mountpoint<input type="text" bind:value={rmPoint} required disabled={remoteSaving} /></label>
        {#if rmProto === 'smb'}
          <label class="field">SMB Username (optional)<input type="text" bind:value={rmUser} disabled={remoteSaving} /></label>
          <label class="field">SMB Password<input type="password" bind:value={rmPass} disabled={remoteSaving} /></label>
        {/if}
        <div>
          <button class="btn primary" type="submit" disabled={remoteSaving}>
            {remoteSaving ? 'Mounting…' : 'Mount Folder'}
          </button>
        </div>
      </form>
    {/if}
  </div>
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
  .action-panel {
    margin-bottom: 16px;
    border-color: var(--warn);
  }
  .create-panel {
    padding: 14px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
  }
  .grid-create {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(170px, 1fr));
    gap: 12px;
  }
  .pool-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    justify-content: flex-end;
  }
  .disk-checklist {
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .disk-pick-row {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 8px;
    padding: 8px 10px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
    cursor: pointer;
    font-size: 13px;
  }
  .disk-pick-row.selected {
    border-color: var(--accent);
    background: var(--accent-bg);
  }
  .disk-pick-row.disabled-row {
    opacity: 0.55;
    cursor: not-allowed;
  }
  .problem-list {
    margin: 6px 0 0;
    padding-left: 18px;
  }
  .pool-activity {
    margin-top: 4px;
    font-size: 12px;
    color: var(--warn);
    overflow-wrap: anywhere;
  }
  @media (max-width: 960px) {
    .pool-actions {
      justify-content: flex-start;
      width: 100%;
    }
  }
</style>
