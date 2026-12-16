{
  description = "Diskyard — privilege-separated Linux file server & storage console (experimental x86_64-linux NixOS support)";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
  };

  outputs =
    { self, nixpkgs }:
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

      vmTest = import ./packaging/nix/vm-test.nix {
        inherit pkgs;
        diskyard = pkgSet.diskyard;
        nixosModule = diskyardModule;
      };
    in
    {
      packages.${system} = {
        inherit (pkgSet) diskyard diskyard-ui;
        nixos-vm-test = vmTest;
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
