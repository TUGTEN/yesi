{
  description = "yesi: Go development shell and daemon";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  inputs.nixpkgs-darwin-x64.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";

  outputs = { self, nixpkgs, nixpkgs-darwin-x64, ... }:
    let
      eachSystem = nixpkgs.lib.genAttrs [
        "aarch64-darwin" "x86_64-darwin" "aarch64-linux" "x86_64-linux"
      ];
      pkgsFor = system:
        (if system == "x86_64-darwin" then nixpkgs-darwin-x64 else nixpkgs).legacyPackages.${system};
    in {
      devShells = eachSystem (system:
        let pkgs = pkgsFor system; in {
          default = pkgs.mkShell {
            packages = with pkgs; [ go stdenv.cc git sqlite ];
            GOTOOLCHAIN = "local";
          };
        });

      packages = eachSystem (system:
        let pkgs = pkgsFor system; in {
          default = pkgs.callPackage ./nix/package.nix {
            src = self.outPath;
            revision = self.rev or "unknown";
          };
        } // nixpkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          local-staging-runtime = import ./test/nixos/local-runtime-vm.nix { inherit pkgs; };
          local-staging-volume-tools = pkgs.e2fsprogs;
          local-staging-builder = import ./test/nixos/local-building-vm.nix {
            inherit pkgs nixpkgs;
            nixpkgsDarwin = nixpkgs-darwin-x64;
          };
        });

      nixosModules.default = { lib, pkgs, ... }: {
        imports = [ ./nix/module.nix ];
        services.yesi.package = lib.mkDefault self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      };
      nixosModules.builder-guest = import ./nix/builder/profile.nix;

      checks = eachSystem (system:
        let
          pkgs = pkgsFor system;
          fixtureRevision = "0123456789012345678901234567890123456789";
        in { inherit (self.packages.${system}) default; }
        // nixpkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          staging-update-vm = import ./test/nixos/staging-update-vm.nix {
            inherit pkgs fixtureRevision;
            yesiPackage = pkgs.callPackage ./nix/package.nix {
              src = self.outPath;
              releaseVersion = "1.4.2";
              revision = fixtureRevision;
            };
          };
        });
    };
}
