# Groundlog

A public photo journal for found pills, blister packs and packaging. One Go binary serves the website and JSON API. PostgreSQL stores reports and processed photographs in the same transaction. The native Android and iOS apps can use the same service.

## Run the service

1. Install Go 1.25 or newer and PostgreSQL 16 or newer. Create an empty database owned by a dedicated service role.
2. Set the environment variables below. Register the exact public callback URL with each enabled identity provider.
3. Build with `go build -mod=vendor -trimpath -o groundlog-server .` and start `./groundlog-server`. The process creates its tables on startup.
4. Configure an HTTPS reverse proxy for the public origin. Forward requests to the loopback listener. Allow at least 6 MiB of request body for image uploads. Set deployment-appropriate request and storage limits, and back up the database including photographs.

| Variable | Meaning |
|---|---|
| `PUBLIC_URL` | Required external HTTPS origin, for example `https://finds.example.org`. |
| `DATABASE_URL` | PostgreSQL DSN, preferably a private socket or a TLS connection with certificate verification. |
| `LISTEN` | Optional bind address. Defaults to `127.0.0.1:8090`. |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | Google OAuth web-application credentials. Register `https://finds.example.org/auth/callback/google`. |
| `MASTODON_CLIENTS` | JSON mapping accepted instance hostnames to registered client credentials. Example `{"social.example":{"id":"…","secret":"…"}}`. On each configured instance register `https://finds.example.org/auth/callback/mastodon` and scope `read:accounts`. |
| `MAX_FINDS_PER_HOUR` | New find submissions per account in a rolling hour, default 120. An invalid photo counts once the server starts processing it. Deleting a find leaves the count in place. Retrying with the same request ID returns the existing find while it exists. |
| `MAX_PHOTO_REPLACEMENTS_PER_HOUR` | Photo replacement attempts per account in a rolling hour, default 60. Clearing a photo and editing only text are exempt. |
| `SMTP_URL`, `MAIL_FROM` | Enable passwordless email sign-in. `SMTP_URL` is `smtps://user:password@mail.example.org:465` (implicit TLS) or `smtp://…:587` (STARTTLS). `MAIL_FROM` is the bare sender address. |
| `GOOGLE_MAPS_API_KEY` | Browser key for the Google Maps JavaScript API used by the `/map` page. Restrict it to your public origin in Google Cloud. Only `/map` relaxes the content security policy for Google Maps. |
| `WEB_ORIGINS` | Optional comma-separated HTTPS origins allowed to call the JSON API from a separately hosted website. |

Provide at least one sign-in provider (email, Google or Mastodon) to accept registrations. A background worker geocodes text locations that have no coordinates, including entries created before coordinates existed, through the public Nominatim service at one request per second. Location text is already public. Serve all requests for an in-progress OAuth login from the same instance during its ten-minute callback window. The public catalogue and identity-provider APIs require outbound HTTPS. Use a secret manager or protected process environment for live credentials.

## Deploy on NixOS

The server flake exports `nixosModules.groundlog` and `nixosModules.default`. On both x86-64 and ARM64 Linux, the module runs the packaged API and website as the `groundlog` system user. By default it provisions a `groundlog` database and owner in local PostgreSQL, connects through the PostgreSQL socket in `/run/postgresql`, and listens on `127.0.0.1:8090`.

After importing this repository into GitHub, add it to your host flake. Replace `YOUR-OWNER`, the hostname and the ACME contact. This example uses the host’s existing `configuration.nix` and hardware configuration. For a local checkout, `inputs.groundlog.url = "path:/absolute/path/to/groundlog-server";` also works.

```nix
{
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  inputs.groundlog.url = "github:YOUR-OWNER/groundlog-server";
  inputs.groundlog.inputs.nixpkgs.follows = "nixpkgs";

  outputs = { nixpkgs, groundlog, ... }: {
    nixosConfigurations.journal = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        ./configuration.nix
        groundlog.nixosModules.groundlog
        {
          services.groundlog = {
            enable = true;
            publicUrl = "https://finds.example.org";
            environmentFile = "/etc/groundlog/groundlog.env";
          };
          services.nginx = {
            enable = true;
            recommendedProxySettings = true;
            virtualHosts."finds.example.org" = {
              forceSSL = true;
              enableACME = true;
              locations."/" = {
                proxyPass = "http://127.0.0.1:8090";
                extraConfig = "client_max_body_size 6m;";
              };
            };
          };
          security.acme.acceptTerms = true;
          security.acme.defaults.email = "admin@example.org";
          networking.firewall.allowedTCPPorts = [ 80 443 ];
        }
      ];
    };
  };
}
```

Point the public DNS record at the host. Create a root-owned, mode `0600` environment file at `/etc/groundlog/groundlog.env`, or set `environmentFile` to the runtime path managed by your secret manager. Supply `GOOGLE_CLIENT_ID` and `GOOGLE_CLIENT_SECRET`, or `MASTODON_CLIENTS`, using the callback URLs above. Keep the file outside the flake and pass its path as a quoted string. Omit `environmentFile` when starting the service without a sign-in provider.

From the host’s flake directory, evaluate the system first, then activate it and check the API.

```sh
nixos-rebuild build --flake .#journal
sudo nixos-rebuild switch --flake .#journal
systemctl status groundlog.service
curl --fail https://finds.example.org/v1/providers
```

For an existing external PostgreSQL service, set `services.groundlog.localPostgres.enable = false;` and supply `DATABASE_URL` in the same environment file. The database role must own the database or have the schema permissions needed for startup migrations. Use certificate verification for a remote connection. Local mode requires PostgreSQL 16 or newer. The module uses the major version selected by the host. For an existing cluster, follow the host’s PostgreSQL backup and major-version upgrade procedures. After rotating credentials in the environment file, restart `groundlog.service`.

The flake also exposes `packages.<system>.groundlog-server`. Run `nix flake check` to check the package and NixOS configurations. On Linux, `nix build .#nixos-vm-test` exercises the service in a NixOS guest.

## Use the journal

The home feed opens on **Photographs**. **All entries** also includes finds without a picture. Each picture opens a detail page with the reported fields. Authors can edit or delete their entries from that page.

In **Settings → Account on this website**, enter an email address to receive a single-use sign-in link (valid 15 minutes, no password), or sign in with Google or a configured Mastodon instance, then choose a unique username. **Map** shows every visible find with coordinates. Create one named device token per mobile app. The plaintext token is displayed once. Tokens expire after one year and can be individually revoked. Account deletion removes the user's finds, photographs and credentials.

Under **Connections**, the finds API defaults to this website. The Anodyne URL defaults to `https://anodyne.wiki` and accepts HTTPS on port 443 with a maximum length of 240 characters. The finds server may use a custom HTTPS port. Its cached substance index is searched by title and abbreviation. The reporter can enter label text or choose **Unknown** if the catalogue is unavailable. A remote finds API must allow this website in its `WEB_ORIGINS`. Save the new server URL first, then verify its own username and device token. The website keeps that token in session storage for the current browser tab. Changing servers clears it. Provider registration and device token management always use the local website account.

AI photo reading is available in the native apps. The server and website have no AI provider keys or inference endpoint.

## Reporting and moderation

Readers who have chosen a username can report another author’s visible entry or block its author on the detail page. Each account can report a find once. A blocked author's finds are hidden in the signed-in reader's feed. A public entry remains visible to other readers until an operator moderates it. Publish a support contact for your deployment and review reports routinely.

A moderator with restricted database access can review pending reports with the following query.

```sql
SELECT f.id, a.username, f.substance, count(*) AS reports
FROM reports r
JOIN finds f ON f.id = r.find_id
JOIN accounts a ON a.id = f.account_id
WHERE NOT f.hidden
GROUP BY f.id, a.username, f.substance
ORDER BY reports DESC, f.id DESC;
```

Use a parameterized admin client to hide a find with `UPDATE finds SET hidden = true WHERE id = $1`. Its public detail and photo endpoints then return 404. Operators can restore the entry by setting the same field to false.

## API contract

Mobile clients authenticate with HTTPS Basic authentication using the local username and device token. Responses are JSON except for photo bytes and empty 204 responses. Errors use `{"error":"…"}`.

| Route | Behavior |
|---|---|
| `GET /v1/providers` | Which identity providers this deployment enables and the accepted Mastodon instance hostnames. |
| `GET /v1/me` | Current username. Returns 401 for a missing or invalid credential. |
| `GET /v1/finds` | Up to 25 newest entries. Add `photos=1` for the gallery, `mine=1` for own entries, or `before=<last id>` for the next page. |
| `POST /v1/finds` | Send `requestId` (UUID) and `substance`. Optional fields are `dose`, `brand`, `location`, `source` (Anodyne URL), `photo`, and `latitude` with `longitude`. Without coordinates the server geocodes `location`. Find responses include `latitude` and `longitude`, or null. A successful response contains the numeric `id`. Reuse the same request ID to retry that submission. |
| `GET /v1/map` | Up to 5000 newest visible finds with coordinates. |
| `GET /v1/finds/{id}` | Reported fields, public author, creation date and `hasPhoto`. |
| `GET /v1/finds/{id}/thumbnail` | JPEG preview with the same visibility as the photo. Preserves aspect ratio, limits the longest side to 500 px, and never upscales. Generated on first request and cached until the photo changes. |
| `GET /v1/finds/{id}/photo` | Processed JPEG. Original JPEG/PNG input is capped at 4 MiB and 12 megapixels. The server re-encodes the upload and strips its metadata. |
| `PATCH /v1/finds/{id}` | Owner update. Send the full set of text fields. Omitting coordinates keeps them while `location` is unchanged. Omit `photo` to preserve the existing one, use an empty string to remove it, or send a base64-encoded JPEG/PNG to replace it. |
| `DELETE /v1/finds/{id}` | Owner deletion, including any associated picture. |
| `GET /v1/substances?q=ibu&source=https%3A%2F%2Fanodyne.wiki` | Returns matching canonical names from the selected Anodyne instance. |
| `POST /v1/finds/{id}/report` | Report a public find. |
| `POST /v1/blocks` | Send `{"username":"…" }` to hide the named author from the current reader's feed. |

## Development and CI

Run `go vet ./...`, `go test -race ./...`, and `go build -mod=vendor -trimpath -o groundlog-server .`. Set `TEST_DATABASE_URL` to a disposable PostgreSQL database to include integration coverage. The locked Nix flake exposes `nix develop`, `nix flake check` and `nix build`. Versioned Go dependencies are vendored.

The GitHub workflow builds the Linux executable, runs PostgreSQL integration and Chromium checks, and publishes the executable with a SHA-256 checksum. To run the browser checks locally, point `TEST_DATABASE_URL` at a disposable database on localhost and build `groundlog-server` first. In `.github/browser`, run `npm ci --ignore-scripts && npm test` with Node 24, OpenSSL and a Chromium executable (`CHROME_BIN` defaults to `/usr/bin/google-chrome`). The browser tooling is only used during testing.

Design and build references are [Better Sober](https://github.com/pilz0/better-sober), [FreakLog Android](https://github.com/pilz0/freaklog-android) and [FreakLog iOS](https://github.com/AnodyneWiki/freaklog-ios).
