{ self, nixpkgs, system }:
let
  inherit (nixpkgs) lib;
  pkgs = nixpkgs.legacyPackages.${system};
  evaluate = module: (lib.nixosSystem {
    inherit system;
    modules = [
      self.nixosModules.default
      {
        boot.isContainer = true;
        system.stateVersion = "26.05";
      }
      module
    ];
  }).config;
  origin = "https://journal.example";
  local = evaluate {
    services.groundlog = {
      enable = true;
      publicUrl = origin;
    };
    services.postgresql.settings.port = 5544;
  };
  external = evaluate {
    services.groundlog = {
      enable = true;
      publicUrl = "https://journal.example:8443";
      listenAddress = "127.0.0.1:9090";
      environmentFile = "/run/secrets/groundlog.env";
      localPostgres.enable = false;
      webOrigins = [ "https://first.example" "https://second.example:8443" ];
      package = pkgs.writeShellScriptBin "test-journal" "exit 0";
    };
  };
  disabled = evaluate {};
  enabledWith = overrides: evaluate {
    services.groundlog = { enable = true; publicUrl = origin; } // overrides;
  };
  valid = config: builtins.all (entry: entry.assertion) config.assertions;
  hasDatabase = config: builtins.elem "groundlog" config.services.postgresql.ensureDatabases;
  ownsDatabase = config: builtins.any (user: user.name == "groundlog" && user.ensureDBOwnership)
    config.services.postgresql.ensureUsers;
  localUnit = local.systemd.services.groundlog;
  externalUnit = external.systemd.services.groundlog;
  ordered = dependency: builtins.elem dependency localUnit.after && builtins.elem dependency localUnit.requires;
  runtimeFiles = lib.toList externalUnit.serviceConfig.EnvironmentFile;
  checks = {
    configurationsEvaluate = valid local && valid external && valid disabled;
    disabledDoesNotEnableServices = !(disabled.systemd.services ? groundlog) && !disabled.services.postgresql.enable;
    localDatabase = local.services.postgresql.enable && hasDatabase local && ownsDatabase local;
    databaseOrdering = builtins.all ordered [ "postgresql.service" "postgresql-setup.service" ];
    localDatabaseSocket = localUnit.environment.DATABASE_URL ==
      "host=/run/postgresql port=5544 dbname=groundlog user=groundlog sslmode=disable";
    localOriginAndListener = localUnit.environment.PUBLIC_URL == origin
      && localUnit.environment.LISTEN == "127.0.0.1:8090";
    unprivilegedService = localUnit.serviceConfig.User == "groundlog"
      && localUnit.serviceConfig.Group == "groundlog"
      && local.users.users.groundlog.isSystemUser
      && localUnit.serviceConfig.NoNewPrivileges
      && localUnit.serviceConfig.ProtectSystem == "strict";
    optInNetworkExposure = !(builtins.elem 8090 local.networking.firewall.allowedTCPPorts)
      && !local.services.nginx.enable;
    externalDatabase = !external.services.postgresql.enable
      && !(externalUnit.environment ? DATABASE_URL)
      && !(builtins.elem "postgresql-setup.service" externalUnit.requires)
      && !(builtins.elem "postgresql.service" externalUnit.after);
    runtimeSecrets = builtins.elem "/run/secrets/groundlog.env" runtimeFiles
      && !(externalUnit.environment ? GOOGLE_CLIENT_SECRET)
      && !(externalUnit.environment ? MASTODON_CLIENTS);
    overrides = externalUnit.environment.LISTEN == "127.0.0.1:9090"
      && externalUnit.environment.PUBLIC_URL == "https://journal.example:8443"
      && externalUnit.environment.WEB_ORIGINS == "https://first.example,https://second.example:8443"
      && externalUnit.serviceConfig.ExecStart == "${external.services.groundlog.package}/bin/test-journal";
    rejectsMissingExternalSettings = !(valid (enabledWith { localPostgres.enable = false; }));
    rejectsInvalidPublicUrl = !(valid (enabledWith { publicUrl = "http://journal.example"; }))
      && !(valid (enabledWith { publicUrl = "https://journal.example/path"; }))
      && !(valid (enabledWith { publicUrl = "https://user@journal.example"; }));
    rejectsInvalidWebOrigin = !(valid (enabledWith { webOrigins = [ "http://reader.example" ]; }));
  };
  failures = builtins.attrNames (lib.filterAttrs (_: ok: !ok) checks);
in
if failures != [] then
  throw "Groundlog NixOS module checks failed: ${lib.concatStringsSep ", " failures}"
else
  pkgs.writeText "groundlog-nixos-module-checks.json" (builtins.toJSON checks)
