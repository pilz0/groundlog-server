{ self }:
{ config, lib, pkgs, ... }:
let
  cfg = config.services.groundlog;
  inherit (lib) mkIf mkOption types;
  pg = config.services.postgresql;
  localDB = cfg.localPostgres.enable;
  # Some nixpkgs releases provision roles in postgresql.service's postStart.
  databaseUnits = lib.optionals localDB (
    [ "postgresql.service" ]
    ++ lib.optional (config.systemd.services ? postgresql-setup) "postgresql-setup.service"
  );
  isHttpsOrigin = value:
    builtins.match ''https://([[:alnum:]._-]+|[[][0-9A-Fa-f:.]+[]])(:[0-9]+)?'' value != null;
in
{
  options.services.groundlog = {
    enable = lib.mkEnableOption "the Groundlog API and photo journal";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression ''groundlog.packages.${pkgs.stdenv.hostPlatform.system}.default'';
      description = "Groundlog server package to run.";
    };

    publicUrl = mkOption {
      type = types.str;
      example = "https://finds.example.org";
      description = "External HTTPS origin used for browser security checks and SSO callback URLs.";
    };

    listenAddress = mkOption {
      type = types.str;
      default = "127.0.0.1:8090";
      example = "[::1]:8090";
      description = "Address and port for the plain HTTP listener behind a TLS reverse proxy.";
    };

    localPostgres.enable = mkOption {
      type = types.bool;
      default = true;
      description = ''
        Provision the groundlog PostgreSQL database and matching login role.
        The local server must expose its Unix socket in /run/postgresql.
      '';
    };

    environmentFile = mkOption {
      type = types.nullOr types.externalPath;
      default = null;
      example = "/run/secrets/groundlog.env";
      description = ''
        Absolute runtime path to a root-protected systemd environment file.
        It may contain GOOGLE_CLIENT_ID, GOOGLE_CLIENT_SECRET, MASTODON_CLIENTS,
        SMTP_URL, MAIL_FROM and GOOGLE_MAPS_API_KEY.
        Set DATABASE_URL here when local PostgreSQL is disabled. A quoted path
        string keeps the file's contents outside the Nix store.
      '';
    };

    webOrigins = mkOption {
      type = types.listOf types.str;
      default = [ ];
      example = [ "https://journal.example.org" ];
      description = "Additional HTTPS origins permitted to call the JSON API from a browser.";
    };

    maxFindsPerHour = mkOption {
      type = types.ints.between 1 100000;
      default = 120;
      description = "Maximum new find submissions per account in a rolling hour.";
    };

    maxPhotoReplacementsPerHour = mkOption {
      type = types.ints.between 1 100000;
      default = 60;
      description = "Maximum photo replacement attempts per account in a rolling hour.";
    };
  };

  config = mkIf cfg.enable {
    assertions = [
      {
        assertion = isHttpsOrigin cfg.publicUrl;
        message = "Set services.groundlog.publicUrl to an HTTPS origin such as https://finds.example.org.";
      }
      {
        assertion = lib.all isHttpsOrigin cfg.webOrigins;
        message = "Each services.groundlog.webOrigins entry must be an HTTPS origin.";
      }
      {
        assertion = localDB || cfg.environmentFile != null;
        message = "With services.groundlog.localPostgres.enable = false, set environmentFile to a runtime file containing DATABASE_URL.";
      }
      {
        assertion = !localDB || lib.versionAtLeast pg.package.version "16";
        message = "Groundlog requires PostgreSQL 16 or newer. Select a supported services.postgresql.package and migrate any existing database before switching major versions.";
      }
    ];

    users.groups.groundlog = { };
    users.users.groundlog = {
      isSystemUser = true;
      group = "groundlog";
      description = "Groundlog service account";
    };

    services.postgresql = mkIf localDB {
      enable = true;
      ensureDatabases = [ "groundlog" ];
      ensureUsers = [ { name = "groundlog"; ensureDBOwnership = true; } ];
      authentication = lib.mkBefore "local groundlog groundlog peer";
    };

    systemd.services.groundlog = {
      description = "Groundlog API and photo journal";
      wantedBy = [ "multi-user.target" ];
      wants = lib.optional (!localDB) "network-online.target";
      after = databaseUnits ++ [ (if localDB then "network.target" else "network-online.target") ];
      requires = databaseUnits;

      environment = {
        PUBLIC_URL = cfg.publicUrl;
        LISTEN = cfg.listenAddress;
        WEB_ORIGINS = lib.concatStringsSep "," cfg.webOrigins;
        MAX_FINDS_PER_HOUR = toString cfg.maxFindsPerHour;
        MAX_PHOTO_REPLACEMENTS_PER_HOUR = toString cfg.maxPhotoReplacementsPerHour;
      } // lib.optionalAttrs localDB {
        DATABASE_URL = "host=/run/postgresql port=${toString pg.settings.port} dbname=groundlog user=groundlog sslmode=disable";
      };

      # lib/pq may otherwise use its connection defaults when a DSN is absent.
      preStart = mkIf (!localDB) ''
        if [ -z "''${DATABASE_URL:-}" ]; then
          echo "Set DATABASE_URL in the Groundlog environment file." >&2
          exit 1
        fi
      '';

      serviceConfig = {
        Type = "exec";
        ExecStart = lib.getExe cfg.package;
        User = "groundlog";
        Group = "groundlog";
        Restart = "on-failure";
        RestartSec = "5s";
        UMask = "0077";
        NoNewPrivileges = true;
        CapabilityBoundingSet = "";
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        ProtectKernelModules = true;
        ProtectKernelTunables = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" "AF_INET6" ];
        RestrictNamespaces = true;
        RestrictSUIDSGID = true;
        LockPersonality = true;
      } // lib.optionalAttrs (cfg.environmentFile != null) {
        EnvironmentFile = cfg.environmentFile;
      };
    };
  };
}
