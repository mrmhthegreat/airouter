# Hosting guide

How to run the airouter server (`airouter serve`) somewhere other people or apps can reach it. It is one Go process with a disk for its database.

Whatever you choose, remember:

- Run **one** server process per database if you can. Several processes on one SQLite file work (tested: no lock errors, no lost counters), but the per-minute rate limit is per process, see [EMBEDDING.md](EMBEDDING.md#several-processes-on-one-sqlite-file).
- Keep the database on a **persistent disk** (`AIROUTER_DB`).
- Set `AIROUTER_SECRET` (encrypts stored provider keys) and **back it up separately** from the DB. If you lose it, stored provider keys cannot be decrypted.
- Set `AIROUTER_ADMIN_TOKEN` to a long random value, or leave it unset to disable the admin API.
- Put the server behind **HTTPS**. Tenant keys travel in headers.
- If a website calls it from the browser, set `-cors https://myapp.example.com` (or `AIROUTER_CORS`).

Generate secrets:

```bash
openssl rand -hex 32     # use one value for AIROUTER_SECRET
openssl rand -hex 24     # another for AIROUTER_ADMIN_TOKEN
```

## A. Your own machine

```bash
make build
export AIROUTER_ADMIN_TOKEN=change-me AIROUTER_SECRET=$(openssl rand -hex 32)
./bin/airouter bootstrap
./bin/airouter tenant add me
./bin/airouter serve -addr :8080
```

## B. Docker

```bash
docker build -t airouter .
docker run -d --name airouter --restart unless-stopped -p 8080:8080 \
  -v $(pwd)/data:/data \
  -e AIROUTER_SECRET=$(openssl rand -hex 32) \
  -e AIROUTER_ADMIN_TOKEN=change-me \
  -e AIROUTER_CORS=https://myapp.example.com \
  -e GROQ_API_KEY=gsk_... -e GEMINI_API_KEY=... \
  airouter

# one-time setup inside the container
docker exec airouter airouter bootstrap -store-keys
docker exec airouter airouter tenant add acme -limit 2000
```

Use the **same** `AIROUTER_SECRET` every time you start the container with the same `data/` folder.

## C. A VPS (Ubuntu) with systemd and HTTPS (Caddy)

1. Copy the binary: `scp airouter you@server:/usr/local/bin/airouter` (from the [latest release](https://github.com/mrmhthegreat/airouter/releases/latest)).
2. Create `/etc/airouter.env`:
   ```
   AIROUTER_DB=/var/lib/airouter/airouter.db
   AIROUTER_SECRET=...
   AIROUTER_ADMIN_TOKEN=...
   AIROUTER_CORS=https://myapp.example.com
   GROQ_API_KEY=...
   ```
   Then `chmod 600 /etc/airouter.env`.
3. Create `/etc/systemd/system/airouter.service`:
   ```ini
   [Unit]
   Description=airouter
   After=network.target

   [Service]
   EnvironmentFile=/etc/airouter.env
   StateDirectory=airouter
   ExecStart=/usr/local/bin/airouter serve -addr 127.0.0.1:8080
   Restart=always
   DynamicUser=yes

   [Install]
   WantedBy=multi-user.target
   ```
4. `sudo systemctl enable --now airouter`
5. Caddy (`/etc/caddy/Caddyfile`) gives automatic HTTPS:
   ```
   api.example.com {
     reverse_proxy 127.0.0.1:8080
   }
   ```
   The server allows requests up to 4 minutes, so keep the proxy timeout at least that long.

## D. Fly.io / Render / Railway (Docker based)

These build the repo's `Dockerfile`. Set the same environment variables as above and attach a **persistent volume mounted at `/data`** (without one, the database and tenants are wiped on every deploy). Run a single instance.

Fly.io example:

```bash
fly launch --no-deploy
fly volumes create data --size 1
# in fly.toml add:  [mounts] source = "data"  destination = "/data"
fly secrets set AIROUTER_SECRET=$(openssl rand -hex 32) AIROUTER_ADMIN_TOKEN=... AIROUTER_CORS=https://myapp.example.com GROQ_API_KEY=...
fly deploy
```

Free tiers and their limits change. Check each provider's current pricing page.

## After the server is up

Use its URL in three places:

1. **OpenAI SDKs:** `base_url = https://api.example.com/v1`, `api_key = air_...`
2. **The docs site:** to call your server from the [reference](https://mrmhthegreat.github.io/airouter/reference.html) (type its URL in the "Server URL" box, the curl examples update) or the [Swagger page](https://mrmhthegreat.github.io/airouter/swagger.html), start it with `-cors https://mrmhthegreat.github.io`.
3. **The CLI from any machine:** `export AIROUTER_URL=https://api.example.com AIROUTER_KEY=air_...` then `airouter me list`.
