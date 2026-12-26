{
  lib,
  buildGoModule,
  buildNpmPackage,
  fetchNpmDeps,
  nodejs_22,
  nfs-utils,
  openssh,
  rsync,
  runCommand,
  samba,
  smartmontools,
  symlinkJoin,
  util-linux,
  src,
  version,
}:

let
  # Shared Go module vendor hash (used by both the OpenAPI generator bootstrap
  # and the final binary build). Computed from go.mod + go.sum.
  goVendorHash = "sha256-p1NG51qoDUTBHHEPa/mvFI7qI4LxO6kIJtdyeSvYJEY=";

  # Hash of the complete npm dependency cache built directly from
  # ui/package.json + ui/package-lock.json.
  uiNpmDepsHash = "sha256-lFr0x2HelNPL8cBAALo6Ar8cSTcPXnn5Bscuo71oY1k=";

  # Fixed, immutable Nix store tool directory compiled into the Nix-built
  # diskyard and diskyardd binaries as a fallback after /run/current-system/sw/bin.
  # Keeps tool resolution strictly on trusted root-owned absolute paths without
  # inheriting $PATH or adding a private mount namespace to diskyardd.
  runtimeTools = symlinkJoin {
    name = "diskyard-runtime-tools-${version}";
    paths = [
      samba
      util-linux
      smartmontools
      nfs-utils
      rsync
      openssh
    ];
  };

  # Search NixOS's root-managed system profile first (so host-matching packages
  # like systemd, ZFS, Samba, NFS, btrfs, restic, rclone, etc. take precedence),
  # then fall back to Diskyard's immutable Nix store tool bundle.
  compiledToolDirs = lib.concatStringsSep ":" [
    "/run/current-system/sw/bin"
    "${runtimeTools}/bin"
    "${runtimeTools}/sbin"
  ];

  goSrc = lib.fileset.toSource {
    root = src;
    fileset = lib.fileset.difference
      (lib.fileset.unions [
        (src + "/go.mod")
        (src + "/go.sum")
        (src + "/cmd")
        (src + "/internal")
      ])
      (lib.fileset.difference
        (lib.fileset.maybeMissing (src + "/internal/web/static"))
        (src + "/internal/web/static/placeholder.txt"));
  };

  uiLockSrc = lib.fileset.toSource {
    root = src + "/ui";
    fileset = lib.fileset.unions [
      (src + "/ui/package.json")
      (src + "/ui/package-lock.json")
    ];
  };

  uiSrc = lib.fileset.toSource {
    root = src + "/ui";
    fileset = lib.fileset.difference
      (lib.fileset.unions [
        (src + "/ui/package.json")
        (src + "/ui/package-lock.json")
        (src + "/ui/index.html")
        (src + "/ui/vite.config.ts")
        (src + "/ui/vite-plugin-docs.mjs")
        (src + "/ui/clean-out-dir.mjs")
        (src + "/ui/svelte.config.js")
        (src + "/ui/tsconfig.json")
        (src + "/ui/public")
        (src + "/ui/src")
        (src + "/ui/test")
      ])
      (lib.fileset.maybeMissing (src + "/ui/src/lib/api.gen.ts"));
  };

  # Stage 1: Build a minimal cmd/diskyard binary (with placeholder.txt) solely
  # to emit the exact OpenAPI 3.1 schema for TypeScript client generation. Its Go
  # build cache is kept as a second output, so stage 3 does not compile the same
  # packages again.
  diskyardOpenapiBin = (buildGoModule {
    pname = "diskyard-openapi-generator";
    inherit version;
    outputs = [
      "out"
      "gocache"
    ];
    src = goSrc;
    vendorHash = goVendorHash;
    subPackages = [ "cmd/diskyard" ];
    env.CGO_ENABLED = 0;
    ldflags = [
      "-s"
      "-w"
      "-X main.version=${version}"
    ];
    doCheck = false;
    postInstall = ''
      cp -r "$GOCACHE" "$gocache"
    '';
    # Fixup could change cached files, which Go finds by their hash.
    dontFixup = true;
  }).overrideAttrs {
    # The cache names the Go toolchain. Stage 3 still may not refer to it.
    disallowedReferences = [ ];
  };

  openapiJson = runCommand "diskyard-openapi.json" { } ''
    ${diskyardOpenapiBin}/bin/diskyard openapi > "$out"
  '';

  # Stage 2: Build the Svelte/Vite console offline with `npm ci` (via
  # buildNpmPackage + fetchNpmDeps), generating the typed API client,
  # type-checking, running UI unit tests, and emitting static assets.
  diskyard-ui = buildNpmPackage {
    pname = "diskyard-ui";
    inherit version;
    src = uiSrc;
    nodejs = nodejs_22;

    npmDeps = fetchNpmDeps {
      name = "diskyard-ui-${version}-npm-deps";
      src = uiLockSrc;
      hash = uiNpmDepsHash;
    };

    makeCacheWritable = true;
    env = {
      PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD = "1";
    };

    postPatch = ''
      cp ${openapiJson} openapi.json
      # The console's Docs section is built from ../docs.
      cp -r ${src + "/docs"} ../docs
      chmod -R u+w ../docs
    '';

    buildPhase = ''
      runHook preBuild
      npm run gen
      npm run check
      npm test
      npx vite build --outDir "$PWD/dist-static" --emptyOutDir
      runHook postBuild
    '';

    installPhase = ''
      runHook preInstall
      mkdir -p "$out"
      cp -r "$PWD/dist-static/." "$out/"
      runHook postInstall
    '';
  };

  # Stage 3: Build static Go binaries with the compiled UI embedded into
  # internal/web/static via //go:embed all:static and trusted NixOS/Nix-store
  # tool search paths compiled in via -ldflags.
  diskyard = (buildGoModule {
    pname = "diskyard";
    inherit version;
    src = goSrc;
    vendorHash = goVendorHash;

    subPackages = [
      "cmd/diskyard"
      "cmd/diskyardd"
    ];

    env.CGO_ENABLED = 0;

    ldflags = [
      "-s"
      "-w"
      "-X main.version=${version}"
      "-X diskyard/internal/driver.extraToolDirs=${compiledToolDirs}"
      "-X diskyard/internal/jobs.extraToolDirs=${compiledToolDirs}"
    ];

    # Go only uses the cache for packages compiled with the same flags, so keep
    # env and GOFLAGS the same as in stage 1 (ldflags only matter for linking).
    preBuild = ''
      cp -r --no-preserve=mode,timestamps ${diskyardOpenapiBin.gocache} "$GOCACHE"
      rm -rf internal/web/static/*
      cp -r ${diskyard-ui}/. internal/web/static/
    '';

    # Go tests include host/integration assumptions exercised by upstream CI;
    # Nix verification runs build + NixOS module eval + service smoke checks.
    doCheck = false;

    passthru = {
      ui = diskyard-ui;
      openapi = openapiJson;
      tools = runtimeTools;
    };

    meta = with lib; {
      description = "Privilege-separated Linux file server & storage console (web, CLI, MCP)";
      license = licenses.asl20;
      platforms = [ "x86_64-linux" ];
      mainProgram = "diskyard";
    };
  }).overrideAttrs {
    # The same modules under another name would be downloaded a second time.
    inherit (diskyardOpenapiBin) goModules;
  };
in
{
  inherit diskyard diskyard-ui;
}
