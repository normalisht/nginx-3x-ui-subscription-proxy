# nginx-3x-ui-subscription-proxy

[Русская версия](README_RU.md)

Merges subscriptions from several [3x-UI](https://github.com/MHSanaei/3x-ui) servers (and optionally third-party VPN services) into a single link. Useful when you run servers in different locations but want clients to add just one subscription.

It is a single Go service in a ~10 MB distroless image: it fetches all sources in parallel, serves `routing.json`, and in standalone mode obtains and renews its own Let's Encrypt certificate. No nginx, certbot or cron.

Each source's response is served from memory for 5 minutes, without a request to the source. If the source is then temporarily unavailable (network, timeout, 5xx, 408, 429, or non-JSON in JSON mode), its last successful response is served, however old it is. A refusal from the source (other 4xx or an empty response) discards the saved response. The memory is cleared when the container restarts.

## Important

1. A client must have the same **subscription ID** on all your 3x-UI servers.
2. Subscription encryption must be enabled on all 3x-UI servers.

## Quick start

```bash
git clone https://github.com/normalisht/nginx-3x-ui-subscription-proxy.git
cd nginx-3x-ui-subscription-proxy
make env    # creates .env from .env.example — fill it in
make up     # build, start, wait for the healthcheck
```

The subscription link is `https://<SITE_HOST>/<SUB>/<subscription_ID>`, e.g. `https://sub.example.com/sub/abc123`.

## Configuration (`.env`)

| Variable | Description |
|---|---|
| `SERVERS` | 3x-UI subscription URLs, space-separated. The client's ID is appended to each: `https://s1.com/sub/` → `https://s1.com/sub/<id>` |
| `EXTERNAL_SUBSCRIPTIONS` | Space-separated third-party subscription URLs. In JSON mode each URL can have a `selective\|` or `full\|` prefix |
| `EXTERNAL_SUBSCRIPTION_HEADERS` | Optional. Headers sent to `EXTERNAL_SUBSCRIPTIONS` to mimic a regular VPN client: `Key: Value`, separated by `;;` or newlines, e.g. `User-Agent: Happ/2.4.1 (Android 13; SDK 33);;Hwid: 1234567890abcdef` |
| `EXTERNAL_SUBSCRIPTIONS_JSON` | `1` — third-party subscriptions return JSON configs; they are merged into one (arrays concatenated, objects merged, duplicate `remarks` numbered) and served as plain JSON, without base64. `SERVERS` are not used in this mode |
| `SUB` | Static part of the subscription path, default `sub` |
| `ALLOWED_IDS` | Allowed subscription IDs, space-separated; others get 404. Empty — any ID. **Always set it with `EXTERNAL_SUBSCRIPTIONS_JSON=1`:** the ID is not sent to the sources, so without the list any `/<SUB>/<anything>` path returns the subscription |
| `SITE_HOST` | Service domain: the certificate is issued for it, and the `routing.json` link points to it |
| `ROUTING_ENABLED` | `1` — prepend links to `https://<SITE_HOST>/routing/routing.json` (routing rules for Happ and similar clients) |
| `EMAIL` | Optional. Let's Encrypt account email (standalone mode) |
| `COMPOSE_FILE` | `compose.edge.yaml` — run behind a shared reverse proxy (see below) |

## Per-source routing

For full Xray configurations, prefix each URL with its profile in `.env` and set `ALLOWED_IDS`.

```dotenv
EXTERNAL_SUBSCRIPTIONS_JSON=1
EXTERNAL_SUBSCRIPTIONS="selective|https://vpn.example/s/first full|https://vpn.example/s/second"
```

1. [selective](routing/selective.json) routes domains in `proxyDomains` and addresses in `proxyIPs` through the VPN. Other traffic goes directly. The profile includes the following groups.

   - Blocklists, Telegram, YouTube and Discord.
   - AI services (`geosite:category-ai-!cn`), including ChatGPT, Gemini, Claude, Cursor, GitHub Copilot and Perplexity.
   - Meta (Instagram, Facebook, WhatsApp), X (Twitter), LinkedIn, Signal, Notion, Spotify, Netflix, Reddit and TikTok.
   - Adult sites (`geosite:category-porn` and `domain:onlyfans.com`).

2. [full](routing/full.json) creates two versions of each server. **🛡️ Без правил** sends all internet traffic through the VPN. In **🛡️ С правилами**, Xray sends traffic to domains in `directDomains` directly. It then checks IPs against the mobile carrier allowlist (`geoip:ru-whitelist`) and routes matches directly too. Other internet traffic goes through the VPN. The list combines multiple carriers and may differ from your network's rules.

   The following services are included in `directDomains`.

   - Shopping and food — Ozon, Wildberries, Avito, Magnit, Samokat, O’KEY, Kuper, VkusVill, Pyaterochka, Perekrestok, Lenta, Auchan, METRO, Dodo Pizza and Vkusno i Tochka.
   - Travel and delivery — 2GIS, Russian Post, Russian Railways, CDEK, Tutu, S7, Pobeda and Aeroflot.
   - Telecom and online services — MegaFon, Yandex, VK, Gosuslugi and MAX.
   - Banking and payments — Alfa-Bank, VTB, PSB, Gazprombank, MTS Bank, OTP Bank and SBP QR payments (`qr.nspk.ru` only).

Both profiles allow direct access to local networks. The `IPOnDemand` strategy resolves domains when evaluating IP rules. Built-in DNS uses DoH through the VPN. The proxy does not probe site availability.

Prefixes work independently of `ROUTING_ENABLED`. The proxy replaces routing rules and DNS servers before merging, preserving outbounds, balancers and loopback failover. Each configuration needs a tagged VPN outbound or balancer and a tagged `freedom` outbound. Unsupported configurations are skipped. Unprefixed sources keep their rules. With at least one profile enabled, the response is always an array.

### Domain updates for full

With `farestzEnabled: true` in [full.json](routing/full.json), the proxy supplements the manual `directDomains` rules with domains from the [farestz list](https://github.com/farestz/whitelists/releases/latest/download/whitedomains.list). It fetches the list in the background at startup and every 6 hours thereafter. Only **🛡️ С правилами** profiles receive new rules when the client next refreshes the subscription. No proxy restart is needed for feed updates.

- The proxy accepts `DOMAIN-SUFFIX` rules, skips public suffixes and removes duplicates. The external list determines which additional domains bypass the VPN. It may differ from your carrier’s list.
- Set `farestzExclude` to bare domain names such as `nspk.ru`. The proxy skips external rules for these domains, their subdomains and any parent domain that would include an excluded name. Manual rules (including `full:qr.nspk.ru`) and IP checks still apply.
- If the download fails or the list is empty or malformed, the proxy keeps the last working version and retries in 15 minutes. Docker stores `.cache/farestz.list` in the `routing-cache` volume. Without a cache, only local rules apply until the first successful download.

Set `farestzEnabled: false` to disable both downloads and cached rules. Restart the service and refresh the subscription after editing `full.json`.

### Automatic server selection

The proxy groups standalone servers from `selective` sources by the country flag in each name. Servers without an unambiguous flag, chained connections, provider balancers, unprefixed sources and `full` sources are excluded from groups.

1. All **🛡️ С правилами** servers from `full` sources appear first, regardless of source order in `.env`.
2. **⚡ Авто · С правилами** and the country profiles labeled **С правилами** follow. They use `selective` rules.
3. **🛡️ Без правил** copies of the `full` servers follow immediately, preserving the provider’s load balancing and failover.
4. **🌐 Авто · Без правил** and the country profiles labeled **Без правил** come next. They send all internet traffic through the VPN, including the mobile carrier allowlist. Only local networks use a direct connection.
5. The remaining original profiles appear last.

Within each block, profiles without an unambiguous flag appear first, followed by countries in alphabetical order by Russian name. Profiles within a country retain their source order.

Within a country, the proxy keeps the first of any identical standalone `selective` profiles, ignoring differences in name. Country groups include each VPN outbound only once, even when local inbounds differ. Distinct connections to the same address are preserved.

Both global profiles use up to five connections per country. The proxy picks distinct addresses in source order, then fills any remaining slots with other connection configurations for those addresses.

In the active profile, the client measures latency using `burstObservatory`. For new connections, `leastPing` picks the available server with the lowest latency. The first VPN server in the group serves as the fallback when no successful measurements are available.

### Obhodiq and Podkop on OpenWrt

Append `?format=obhodiq` to your `/<SUB>/<id>` subscription URL and enter it in Obhodiq. The same `ALLOWED_IDS` restrictions apply. This requires JSON mode and source prefixes. Keep the original URL in Happ and Incy.

- The router receives individual VLESS links with unique names and no Xray rules. Duplicate links are merged. Obhodiq exports the links to Podkop, where URLTest handles automatic selection.
- The proxy uses standalone TCP or gRPC connections with TLS or Reality from `selective` and the primary outbound marked 🛡️ from each `full` profile. To reserve these for manual use, disable them in Obhodiq and enable them as needed.
- Chained connections, custom masking, certificate pinning and separate TLS verification names are excluded. These connections may require a full Xray client.

In the Podkop section, configure two remote lists on the subscription host. These paths are fixed and contain no ID or key. The public lists contain no VPN server configuration.

| Podkop field | Path |
|---|---|
| Remote domain lists | `/routing/podkop/domains.json` |
| Remote subnet lists | `/routing/podkop/subnets.json` |

When a `selective` source is configured, the proxy converts `proxyDomains` and `proxyIPs` in [selective.json](routing/selective.json) to sing-box version 3 rule sets. It expands categories using GeoSite and GeoIP downloaded over HTTPS from the URLs in `routing.json`. Matching covers exact domains, suffixes, keywords, regular expressions and IPv4. Podkop 0.7 uses an IPv4 subnet set. Podkop controls DNS and local network handling. Community lists add extra rules, so disable them to match `selective`.

The server refreshes both lists at startup and every 6 hours. On failure it keeps the last working pair and retries after 15 minutes. It reuses `.cache/podkop.json` when the source rules and database URLs match. Without a cache the server returns HTTP 503 until the first successful download. The router has its own update interval in Podkop.

### Automatic GeoIP and GeoSite downloads

When at least one URL has a prefix, the proxy sends a shared `NormanProject` profile in the `routing` HTTP header. It includes `Geoipurl` and `Geositeurl` from [routing.json](routing.json) and the `geoip:` and `geosite:` categories from the configured profiles. When importing the subscription, the client downloads both files directly from those URLs (Runet Freedom by default). Each server keeps its own rules in the JSON body.

- [Happ](https://www.happ.su/main/ru/dev-docs/routing) uses the listed categories for chunked files. The proxy changes `LastUpdated` at midnight UTC. The client receives the new timestamp on the next subscription refresh.
- [Incy](https://docs.incy.cc/routing/) uses full files. The `routing-geo-update-interval: 24` header requests daily checks unless the user selects a different interval.

After editing `.env`, `routing.json` or the files in `routing/`, run `make restart` and refresh the subscription in the client. When running outside Docker from the project root, the proxy reads `routing/` and uses the local `routing.json` for the download URLs if the default file `/srv/routing/routing.json` is missing.

## Modes

**Standalone** (`compose.yaml`, default): the service listens on ports 80 and 443 and gets a Let's Encrypt certificate for `SITE_HOST` on the first HTTPS request (TLS-ALPN-01 or HTTP-01). Certificates are kept in the `certs` volume. Port 80 redirects to HTTPS.

**Behind a shared reverse proxy** (`compose.edge.yaml`): plain HTTP on `subproxy:8080` in the external Docker network `proxy`, no published ports. TLS is the proxy's job — see [edge-proxy](https://github.com/normalisht/edge-proxy). Set `COMPOSE_FILE=compose.edge.yaml` in `.env`.

## Endpoints

| Path | Response |
|---|---|
| `/<SUB>/<id>` | merged subscription in base64 or JSON. Returns `502` if no usable configuration is available |
| `/routing/routing.json` | routing rules from `routing.json` (mounted — edit and `make restart`) |
| `/healthz` | `ok` |

Sources are fetched in parallel with a 10-second timeout each; an unavailable source is skipped and logged (host only — subscription IDs are not logged). TLS verification of sources is disabled on purpose: 3x-UI panels often use self-signed certificates.

## Commands

`make help` lists everything: `up`, `down`, `restart` (apply `.env`/`routing.json` changes), `update` (`git pull` + restart), `status`, `logs`, `check` (gofmt, vet, tests).

## Deploy

CI/CD is GitHub Actions: PRs run `ci.yml` (golangci-lint + `make check`); after merging to main, `release.yml` builds the image in GHCR (`latest` + sha tags) and automatically deploys it to the VPS over SSH. Rollback/redeploy — run the «Релиз» workflow manually with a tag. See `docs/DEPLOY.md` for details (in Russian).

## License

MIT, see `LICENSE`.
