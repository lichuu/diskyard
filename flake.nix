{
  description = "Diskyard — privilege-separated Linux file server & storage console (experimental x86_64-linux NixOS support)";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    # Only for Rustic: Diskyard needs 0.12, and NixOS 26.11 has 0.11.
    nixpkgs-rustic.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-rustic,
    }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      version = "${nixpkgs.lib.fileContents ./VERSION}-dev";

      pkgSet = pkgs.callPackage ./packaging/nix/package.nix {
        src = ./.;
        inherit version;
      };

      diskyardModule = import ./packaging/nix/module.nix {
        defaultPackage = pkgSet.diskyard;
      };

      checkSet = import ./packaging/nix/checks.nix {
        inherit nixpkgs pkgs system;
        diskyard = pkgSet.diskyard;
        nixosModule = diskyardModule;
      };

      rustic = nixpkgs-rustic.legacyPackages.${system}.rustic;

      # Booted VMs: built on their own, never by `nix flake check`.
      vmTest =
        file: extra:
        import file (
          {
            inherit pkgs;
            diskyard = pkgSet.diskyard;
            nixosModule = diskyardModule;
          }
          // extra
        );
    in
    {
      packages.${system} = {
        inherit (pkgSet) diskyard diskyard-ui;
        inherit rustic;
        nixos-vm-test = vmTest ./packaging/nix/vm-test.nix { };
        nixos-vm-test-nfs = vmTest ./packaging/nix/vm-test-nfs.nix { };
        nixos-vm-test-storage = vmTest ./packaging/nix/vm-test-storage.nix { inherit rustic; };
        nixos-vm-test-restore = vmTest ./packaging/nix/vm-test-restore.nix { inherit rustic; };
        default = pkgSet.diskyard;
      };

      apps.${system} = {
        diskyard = {
          type = "app";
          program = "${pkgSet.diskyard}/bin/diskyard";
          meta.description = "Diskyard CLI, web console, and MCP server";
        };
        diskyardd = {
          type = "app";
          program = "${pkgSet.diskyard}/bin/diskyardd";
          meta.description = "Diskyard privileged Linux host agent";
        };
        default = self.apps.${system}.diskyard;
      };

      nixosModules = {
        diskyard = diskyardModule;
        default = diskyardModule;
      };

      checks.${system} = {
        package = pkgSet.diskyard;
        inherit (checkSet) nixos-module-eval service-smoke;
      };
    };
}
