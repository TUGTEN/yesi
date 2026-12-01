{
  description = "yesi synthetic notes fixture";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  inputs.nixpkgs-darwin-x64.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";
  outputs = { self, nixpkgs, nixpkgs-darwin-x64 }: let
    systems = [ "aarch64-darwin" "x86_64-darwin" "aarch64-linux" "x86_64-linux" ];
    each = nixpkgs.lib.genAttrs systems;
    pkgsFor = system: (if system == "x86_64-darwin" then nixpkgs-darwin-x64 else nixpkgs).legacyPackages.${system};
  in {
    packages = each (system: { default = (pkgsFor system).buildGoModule {
      pname = "notes-fixture"; version = "1"; src = ./.; vendorHash = null;
      subPackages = [ "cmd/notes" ]; env.CGO_ENABLED = "1";
      checkPhase = ''runHook preCheck; go test -mod=vendor ./...; runHook postCheck'';
    }; });
    checks = each (system: { inherit (self.packages.${system}) default; });
  };
}
