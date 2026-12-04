{ pkgs, module }:
pkgs.testers.runNixOSTest {
  name = "groundlog-deployment";

  # Prefer hardware acceleration when available. QEMU can also run this check in TCG.
  requiredFeatures.kvm = false;
  qemu.forceAccel = false;

  nodes.journal = { config, lib, pkgs, ... }: {
    imports = [ module ];
    services.groundlog = {
      enable = true;
      publicUrl = "https://journal.test";
      environmentFile = "/run/groundlog-fixture/credentials.env";
      webOrigins = [ "https://reader.test" ];
    };

    # Only this test fixture exposes PostgreSQL to the second guest.
    services.postgresql = {
      enableTCPIP = true;
      ensureDatabases = [ "remote_journal" ];
      ensureUsers = [ { name = "remote_journal"; ensureDBOwnership = true; } ];
      authentication = lib.mkBefore "host remote_journal remote_journal all scram-sha-256";
    };
    networking.firewall.allowedTCPPorts = [ 443 5432 ];
    services.nginx = {
      enable = true;
      virtualHosts."journal.test" = {
        onlySSL = true;
        sslCertificate = "/run/groundlog-fixture/public.crt";
        sslCertificateKey = "/run/groundlog-fixture/private.key";
        locations."/".proxyPass = "http://127.0.0.1:8090";
      };
    };
    systemd.services.groundlog-fixture = {
      serviceConfig = {
        Type = "oneshot";
        RemainAfterExit = true;
        RuntimeDirectory = "groundlog-fixture";
        UMask = "0077";
      };
      script = ''
        ${pkgs.openssl}/bin/openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
          -subj '/CN=journal.test' -addext 'subjectAltName=DNS:journal.test' \
          -keyout /run/groundlog-fixture/private.key -out /run/groundlog-fixture/public.crt
        chgrp nginx /run/groundlog-fixture/private.key
        chmod 0640 /run/groundlog-fixture/private.key
        chmod 0644 /run/groundlog-fixture/public.crt
        {
          echo GOOGLE_CLIENT_ID=vm-check
          printf 'GOOGLE_CLIENT_SECRET=%s\n' "$(${pkgs.openssl}/bin/openssl rand -hex 32)"
        } > /run/groundlog-fixture/credentials.env
      '';
    };
    systemd.services.nginx = {
      requires = [ "groundlog-fixture.service" ];
      after = [ "groundlog-fixture.service" ];
    };
    systemd.services.groundlog = {
      requires = [ "groundlog-fixture.service" ];
      after = [ "groundlog-fixture.service" ];
    };
    environment.systemPackages = [ pkgs.curl config.services.postgresql.finalPackage ];
    virtualisation.memorySize = 768;
  };

  nodes.remote = { lib, pkgs, ... }: {
    imports = [ module ];
    services.groundlog = {
      enable = true;
      publicUrl = "https://remote.test";
      localPostgres.enable = false;
      environmentFile = "/run/secrets/groundlog.env";
    };
    # Inject a runtime-generated database credential before the first start.
    systemd.services.groundlog.wantedBy = lib.mkForce [];
    environment.systemPackages = [ pkgs.curl ];
    virtualisation.memorySize = 512;
  };

  testScript = ''
    import json
    import secrets
    from shlex import quote

    start_all()
    journal.wait_for_unit("postgresql-setup.service")
    journal.wait_for_unit("groundlog.service")
    journal.wait_for_unit("nginx.service")
    remote.wait_for_unit("multi-user.target")

    with subtest("HTTPS reverse proxy, runtime credentials and public gallery"):
        https = "curl -fsS --noproxy '*' --cacert /run/groundlog-fixture/public.crt --resolve journal.test:443:127.0.0.1 https://journal.test"
        journal.wait_until_succeeds(https + "/v1/finds > /dev/null")
        assert "<title>Field finds · Groundlog</title>" in journal.succeed(https + "/")
        assert json.loads(journal.succeed(https + "/v1/finds")) == []
        assert json.loads(journal.succeed(https + "/v1/providers"))["google"] is True
        journal.succeed("test $(stat -c %a /run/groundlog-fixture/credentials.env) = 600")
        journal.fail("runuser -u groundlog -- cat /run/groundlog-fixture/credentials.env")
        remote.fail("curl -fsS --connect-timeout 2 http://journal:8090/v1/finds")
        headers = journal.succeed(https + "/v1/finds -D - -o /dev/null -H 'Origin: https://reader.test'").lower()
        assert "access-control-allow-origin: https://reader.test" in headers
        journal.fail(https + "/v1/finds -H 'Origin: https://unlisted.test'")

    with subtest("external database on a separate guest"):
        password = secrets.token_hex(24)
        sql = "ALTER ROLE remote_journal PASSWORD '" + password + "'"
        journal.succeed("runuser -u postgres -- psql -v ON_ERROR_STOP=1 -c " + quote(sql))
        # The private, isolated VM network uses TCP here. Production external
        # databases should use a verified TLS connection.
        settings = "DATABASE_URL=postgres://remote_journal:" + password + "@journal:5432/remote_journal?sslmode=disable"
        remote.succeed("install -d -m 700 /run/secrets && umask 077 && printf '%s\\n' " + quote(settings) + " > /run/secrets/groundlog.env")
        remote.succeed("systemctl start groundlog.service")
        remote.wait_for_unit("groundlog.service")
        remote.wait_until_succeeds("curl -fsS http://127.0.0.1:8090/v1/finds > /dev/null")
        assert json.loads(remote.succeed("curl -fsS http://127.0.0.1:8090/v1/finds")) == []
        remote.fail("systemctl is-active --quiet postgresql.service")
        assert journal.succeed("runuser -u postgres -- psql -At -d remote_journal -c \"SELECT to_regclass('public.finds')\"").strip() == "finds"
  '';
}
