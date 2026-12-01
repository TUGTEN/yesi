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
          default = pkgs.buildGoModule {
            pname = "yesi";
            version = "0.1.0-dev";
            src = ./.;
            subPackages = [ "cmd/yesi" "cmd/yesid" ];
            vendorHash = null;
            env.CGO_ENABLED = "1";
            checkPhase = ''
              runHook preCheck
              go test -mod=vendor ./...
              runHook postCheck
            '';
          };
        });

      checks = eachSystem (system: { inherit (self.packages.${system}) default; });
    };
}
