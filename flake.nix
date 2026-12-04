{
  description = "Groundlog Go server, website and NixOS service";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      linuxSystems = [ "x86_64-linux" "aarch64-linux" ];
      each = lib.genAttrs (linuxSystems ++ [ "aarch64-darwin" ]);
    in {
      nixosModules.groundlog = import ./nix/module.nix { inherit self; };
      nixosModules.default = self.nixosModules.groundlog;

      packages = each (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          server = pkgs.buildGoModule {
            pname = "groundlog-server";
            version = "0.1.0";
            src = lib.fileset.toSource {
              root = ./.;
              fileset = lib.fileset.unions [
                (lib.fileset.fileFilter (file: file.hasExt "go") ./.)
                ./go.mod ./go.sum ./vendor ./openapi.json ./schema.sql ./web
              ];
            };
            vendorHash = null;
            ldflags = [ "-s" "-w" ];
            postInstall = ''
              ln -s server "$out/bin/groundlog-server"
            '';
            meta.mainProgram = "groundlog-server";
          };
        in {
          default = server;
          groundlog-server = server;
        } // lib.optionalAttrs (lib.elem system linuxSystems) {
          nixos-vm-test = import ./nix/vm-test.nix { inherit pkgs; module = self.nixosModules.groundlog; };
        });

      checks = each (system: {
        package = self.packages.${system}.groundlog-server;
      } // lib.optionalAttrs (lib.elem system linuxSystems) {
        nixos-module = import ./nix/tests.nix { inherit self nixpkgs system; };
      });

      devShells = each (system: let pkgs = nixpkgs.legacyPackages.${system}; in {
        default = pkgs.mkShell { packages = [ pkgs.go pkgs.postgresql ]; };
      });
    };
}
