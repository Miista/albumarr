# soulseerr

*Search for an album. See whether you already have it. Ask for it.*

soulseerr is a small request front end for [SoulSync](https://github.com/Nezreka/SoulSync),
in the spirit of Seerr for movies and TV. It searches, shows what is already in the
library, opens an album's details and track list, and lets people **ask for a whole album,
some of its tracks, or a pasted playlist**. Once an approver says yes, the request goes to
SoulSync, onto the asker's own wishlist (or as their own playlist), and SoulSync does the
rest: finding, downloading, tagging, filing. soulseerr keeps no track of downloads; that is
SoulSync's to show.

## What it does

A search page with an album poster grid, 24 results at a time: a **Show more** button
fetches the next page (up to ten pages, 240 results; past that, refine the query). Each
card shows the cover, a **type badge** (Album, EP, Single, …), secondary types (Live,
Soundtrack, Compilation, …) as small tags, and one of two chips:

| Chip | Meaning |
|---|---|
| **In library** | Every track of the album is in the library. |
| **4/12** | Some of its tracks are: it can still be requested, and SoulSync fetches the rest. |
| **Pending approval** | Someone asked for it and an approver has not decided yet. |

The library chips come a moment after the results: once the cards show, the page asks
`GET /api/library/owned?ids=…` for the albums on screen (at most 60 at a time). soulseerr
reads their track lists from the metadata service (cached, in parallel) and asks SoulSync
about every track of all of them in one question (`POST /api/enhanced-search/library-check`,
the route SoulSync's own search page badges its results with). It matches by title and
artist, the way SoulSync does, because the library mostly carries no MusicBrainz IDs. A
match on the album's name alone is not trusted, since it can be a few of its tracks. If
SoulSync cannot be asked, the cards simply have no chip.

Clicking a card opens the album: a large cover, release date, rating, genres, a link to
MusicBrainz, how many of its tracks are in the library, and the **track list** from the
most representative edition (the most common track count among its editions, earliest
first), each track with a tick when SoulSync has it. On a compilation each track shows
its own artist. An open album has its own URL (`#album=<id>`).

## Asking for music

Three things can be asked for, all through the same approval flow:

- **An album, or some of its tracks**: **Request** on its page opens a dialog, as Seerr
  does for a series' seasons. It lists the tracks with nothing ticked: **All missing
  tracks** at the top, a box per disc on a multi-disc album, and the ones already in the
  library marked and left out. Nothing can be sent until something is ticked. With every missing track ticked the button reads **Request
  album** and asks for the album; with fewer it reads **Request 3 tracks** and asks for
  those. Once approved they go onto the asker's SoulSync wishlist, which downloads tracks
  that share an album as one album (an album-bundle search, where whole-album sources such
  as Lidarr take part). An album whose every track is in the library shows a greyed **In
  library** instead.
- **A playlist**: paste a link (Spotify, Apple Music, Deezer, YouTube) into the search
  box. SoulSync reads it, the page lists its tracks, and **Request** asks for it. Once
  approved it becomes a mirrored playlist in SoulSync, owned by the asker, and SoulSync's
  pipeline starts on it at once. Link detection is SoulSync's own, vendored with its MIT
  notice.

An album or tracks are sent with the album as MusicBrainz describes it: its title, its
own artist (*Various Artists* for a compilation), its type (album, single, EP,
compilation), its release date and track count, and each track's number and own artist.
That is what makes SoulSync file a compilation's tracks under the compilation instead of
under each track's artist. Only the album's MusicBrainz ID and the picked recording IDs
come from the page; everything else is read again on the server.

After an approval soulseerr tells SoulSync to start at once (`POST /api/v1/wishlist/process`)
rather than waiting for its timer. If SoulSync is busy the request is still approved, says
*starts with SoulSync's next run*, and SoulSync takes it then.

## Requests and approval

Anyone let in can ask; **nothing reaches SoulSync until an approver says yes**. A request
is recorded and *pending*; the album shows **Pending approval**, and nobody can ask for it
again meanwhile (a second click by anyone is told it is already waiting). An approver then
approves it, which hands it to SoulSync, or declines it with a reason. A declined request
can be asked for again, as a new record, and the old decision stays as history. An
approver's or admin's own request is approved at once, marked automatic.

- One pending request per album (and per set of picked tracks, and per playlist), enforced
  by the database. Approving and declining are decided once: a second decision is a `409`.
- If SoulSync cannot take it at approval time, the request stays pending with the reason,
  to be approved again.
- An album SoulSync says is already in the library is not recorded: the page says so.
- An approved request does not block a new one: if the album is still not in the library,
  its page shows **Request again**, with a note that it was approved before (by you, or
  "requested", never naming anyone else).

| Endpoint | Who |
|---|---|
| `POST /api/album/{id}/request` | any user: the whole album |
| `POST /api/album/{id}/tracks/request` with `{"recordings": [...]}` | any user: some tracks, by MusicBrainz recording ID |
| `POST /api/playlist/preview`, `POST /api/playlist/request` | any user: read a pasted link, ask for it |
| `GET /api/artists?q=`, `GET /api/artist/{id}` | any user: artist matches, and an artist's albums |
| `GET /api/requests?scope=mine` | any user: their own |
| `GET /api/requests?scope=pending` | approvers: the queue, oldest first |
| `GET /api/requests?scope=all` | admins: everything, with history |
| `POST /api/requests/{id}/approve`, `/decline` (`{"reason": "…"}`) | approvers |
| `DELETE /api/requests/{id}` | admins: any request. Anyone else: their own while it is pending (shown as **Cancel**). Only the record goes; SoulSync is not touched. |
| `GET /api/issues` (`?fresh=1` to check again) | admins |

Each list returns at most 200 records. Every decision is logged with who made it.

The pages for it:

- **Requests** (everyone): a user sees their own; an approver also sees what waits on
  them; an admin sees everyone's. Each request shows who asked (to approvers and admins),
  what happened, the decline reason and who decided. Track requests read "Paranoid
  Android" or "3 tracks from OK Computer", with the tracks listed. The menu sorts (*Most
  recent*, *Last modified*) and filters (*All*, *Pending*, *Approved*, *Starting later*,
  *Declined*). A count of what is pending shows in the nav.
- **Settings → SoulSync** (admins): SoulSync's address and API key, with **Test
  connection**, which says whether the key is an admin key and how many profiles it sees.
  A save takes effect at once, no restart. The saved key is never shown again; leave the
  field empty to keep it. Changing the address means typing the key again, so a saved key
  is never sent somewhere new.
- **Settings → Users** (admins): everyone who has signed in, with an Approver checkbox,
  and each person's **SoulSync profile** (see below). Both save at once.

**Deleting.** On a phone or tablet a row slides left to reveal **Delete** (or **Cancel**),
as on iOS. With a mouse the button stays in the row and a second press confirms.

### Whose wishlist: SoulSync profiles

Everything approved is made in the **asker's** SoulSync profile, never the approver's:
their wishlist, their playlist, synced to their own media-server account. soulseerr's API
key must therefore be a SoulSync **admin** key, which may act for another profile
(`X-Profile-Id` on `/api/v1`, `profile_id` on `mirror-playlist` since
Nezreka/SoulSync#2379).

SoulSync cannot be asked which profile belongs to an identity-provider account, so
Settings → Users links each person to a profile (`POST /api/users/soulsync-profile` with
`{"sub", "profile"}`, `null` to unlink; `GET /api/soulsync/profiles` lists the choices).
A person who is not linked is matched by name: the one profile whose name is theirs,
ignoring case. The match is shown as *By name: …* and is linked for good at their first
approved request. A person with no link and no match has their requests stay pending,
with the approver told why, until an admin links them.

## Where the data comes from

Albums are identified everywhere by their MusicBrainz release-group ID.

| Source | Used for | Why |
|---|---|---|
| **MusicBrainz** | Search | Its ranking is the best available. About one request per second is allowed, so searches are queued, cached, and typing is debounced. |
| **Lidarr's hosted metadata service** (`api.lidarr.audio`) | Album details, editions, tracks (with recording IDs and each track's artist), artists' release groups and photos | Cached at the edge, no practical rate limit. It has no documented API for third parties, so the base URL is configurable and a failure only means "details unavailable". It is only a metadata source: no Lidarr of yours is involved. |
| **Lidarr's image CDN** (`images.lidarr.audio`) | Covers, a cache in front of the Cover Art Archive | More dependable than archive.org's storage nodes. Covers are re-served by soulseerr, so the browser never talks to anyone else. |
| **SoulSync** | What is in the library; taking requests | It is where the library lives and what fetches music. If it is unreachable the pages still work, just without chips, and nothing can be approved. |

The SoulSync routes soulseerr uses are behind one small client (`internal/soulsync`).
Most are its documented `/api/v1` (wishlist); the playlist and library-check routes are
the ones its own web UI uses, which can change with a SoulSync release, so pin the image.

## Issues

An admin-only **Issues** page (a count shows in the nav) lists what is wrong with
soulseerr's own setup, each with what it means and what to do. **Check again** runs the
checks at once; the nav count is remembered for 30 seconds.

| Issue | Severity |
|---|---|
| SoulSync is not set up (Settings → SoulSync) | error |
| SoulSync's API key is read-only (requests are off until it is an admin key) | error |
| SoulSync rejected the API key | error |
| SoulSync cannot be reached | error |
| A notification setting from the environment cannot be used | error |
| The login is off, or no admin group is set | warning |

The key is checked at startup too: a read key turns requests off and the log says so.
A SoulSync that does not answer yet is not held against the key. An issue never contains
an API key or a bad value from the environment.

## Notifications

Push messages through **ntfy**, modelled on Seerr's. Settings → Notifications (admins)
holds the server address, authentication (none, user and password, or an access token), a
priority, tags, the application address (so a message opens the right page) and whether
to attach the album cover. **Send test** sends what is on the page before it is saved.

- **The shared channel**: one topic with a checklist of events, meant for whoever approves.
- **Each person**, on their own **Account** page: their own topic, and which of
  *approved, declined, starting later* they want to hear about, for their own requests.
  A topic belongs to one person (case-insensitive); the page offers a random one, since
  anyone who knows a topic's name on an open ntfy server can read it.

| Event | Shared channel | The requester |
|---|---|---|
| A request is waiting for approval | yes | |
| A request was approved automatically (an approver's or admin's own) | yes | |
| A request was approved | yes | yes |
| A request was declined (with the reason) | yes | yes |
| An approved request could not be started yet (SoulSync busy) | yes | yes |

There is no "it has arrived" message: what happens after SoulSync has a request is
SoulSync's to tell. Nobody is told about their own action. Sending is asynchronous and
never holds up a request.

Settings pin with `SOULSEERR_SETTING_NOTIFICATIONS_<ENABLED|URL|TOPIC|TAGS|AUTH|USERNAME|PASSWORD|TOKEN|PRIORITY|EMBED_POSTER|TYPES|APP_URL>`:
a non-empty variable wins over what is saved, and the field shows **Managed by `<VAR>`**
and is read-only. The server address and credentials lock together, so a pinned token can
never be sent to an address typed into the page. `SOULSEERR_SETTINGS_READONLY=true` locks
every setting on the page.

### Logging

soulseerr logs to stdout (`SOULSEERR_SETTING_LOG_LEVEL`, the container runs at `debug`):

- **Every request it serves**: method, path, status, bytes, time, the signed-in user's
  subject, the client address. The page's own files and `/healthz` are `debug`,
  everything else `info`, a 4xx `warn`, a 5xx `error`.
- **Every request it makes** (MusicBrainz, the metadata service, the cover CDN, SoulSync,
  ntfy, the identity provider): method, host, path, status, time.
- **What happened to a request** (asked, approved, declined, deleted, who by), profile
  links, settings changes, notifications sent or failed.
- **Never** a body, a header, a cookie, an API key or token, or the value of a query
  parameter whose name looks like a secret.

MusicBrainz is asked again once, after two seconds or what it asks for (at most five),
when a request fails in a way that often passes by itself.

### Pages and look

- **Album pages** open as pages of their own (`#album=<id>`, with where they were opened
  from in the address), and each nav tab keeps its place like the tabs of a phone app.
- **Browsing by artist**: searching also finds artists (at most six, MusicBrainz score 50
  or more). An artist's page (`#artist=<id>`) lists every release group the metadata
  service has for them, newest first, in tabs for **Albums**, **EPs**, **Singles** and
  **More**, each card with the **In library** chip, asked for the whole page at once. The
  artist's photo is fetched by soulseerr itself, only from the image CDN, shrunk and served
  as JPEG (`GET /api/artist/{id}/photo`).
- **Light and dark** follow the device (**Auto**), or a choice in the top bar or under
  Account → Appearance, remembered in the browser and set before the first paint.
- **Loading** shows grey skeleton shapes laid out like the real content; spinners are kept
  for buttons whose action is under way.
- On a phone the nav is a bottom tab bar, as in Reaparr.

## Running the image

```yaml
services:
  soulseerr:
    image: ghcr.io/miista/soulseerr:latest
    restart: unless-stopped
    ports: ["127.0.0.1:8768:8768"]   # or put it behind your reverse proxy instead
    environment:
      SOULSEERR_SETTING_MUSICBRAINZ_CONTACT: https://example.org/you   # required
      # SoulSync can be set in Settings → SoulSync instead; set here, it is locked there.
      SOULSEERR_SETTING_SOULSYNC_URL: http://soulsync:8008
      SOULSEERR_SETTING_SOULSYNC_API_KEY: sk_...                       # an admin-scope SoulSync key
    volumes:
      - soulseerr-data:/app/data
volumes:
  soulseerr-data:
```

- **Platforms and tags.** `linux/amd64` and `linux/arm64`. `latest` follows the main
  branch, `next` the `next` branch (soulseerr before it lands on main), `1.2.3` and `1.2` follow releases, and a short commit id pins an exact build.
  Each image carries a build provenance attestation and an SBOM.
- **What is in it.** The static binary and nothing else (distroless: no shell, no package
  manager). `soulseerr version` prints the version.
- **Who it runs as.** uid 65532 unless you choose another (`user: "1000:1000"`). A bind
  mount must be writable by that user. The root filesystem can be read-only.
- **Health.** The image has a `HEALTHCHECK` on its own `/healthz`.
- **Before anyone can reach it.** A fresh install has no login: **the first visitor creates
  the admin account**. Keep the port private until you have, or set the `SOULSEERR_OIDC_*`
  variables first, which keeps setup closed.
- **Updating and backing up.** The database migrates itself at start, and an older build
  refuses a database from a newer schema, so keep `backup/soulseerr.db` (written every six
  hours) before an upgrade you may want to undo.

## Configuration

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `SOULSEERR_SETTING_MUSICBRAINZ_CONTACT` | yes | | An email address or a project URL. MusicBrainz requires a way to contact whoever runs an application, in the User-Agent. It is sent to MusicBrainz only. |
| `SOULSEERR_SETTING_SOULSYNC_URL` | no, if set in Settings → SoulSync | | SoulSync's address, as soulseerr reaches it |
| `SOULSEERR_SETTING_SOULSYNC_API_KEY` | no, if set in Settings → SoulSync | | A SoulSync API key with the **admin** scope (Settings → SoulSync API). A read key turns requests off. |
| `SOULSEERR_SETTING_NOTIFICATIONS_*` | no | | The ntfy settings (see Notifications) |
| `SOULSEERR_SETTINGS_READONLY` | no | off | `true` locks the Settings page |
| `SOULSEERR_DATA_DIR` | no | `/app/data` | Where `soulseerr.db`, `backup/` and `auth/` are kept |
| `SOULSEERR_SETTING_MUSICBRAINZ_URL` | no | public MusicBrainz | Another MusicBrainz web service (WS/2) |
| `SOULSEERR_SETTING_METADATA_URL` | no | `https://api.lidarr.audio/api/v0.4` | Another metadata service |
| `SOULSEERR_SETTING_COVER_URL` | no | Lidarr's image CDN | Another cover source with the Cover Art Archive's paths |
| `SOULSEERR_SETTING_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error` |
| `SOULSEERR_ADDR` | no | `127.0.0.1:8768` | Listen address. The image sets `:8768`. |

Setting either SoulSync variable locks both fields on the page together, so a key typed
there is never paired with an address it was not meant for.

The `SOULSEERR_SETTING_LIDARR_*` variables of earlier versions are no longer used; one
that is still set is reported in the log.

## Storage

Everything soulseerr keeps lives in one SQLite database, `soulseerr.db` in the data
directory (pure-Go driver, `modernc.org/sqlite`): the users (approvers, SoulSync profile
links), the request records, the SoulSync address and key, and the notification settings.
The file is 0600 and so is its write-ahead log, because it holds the SoulSync key and the
ntfy credentials. The schema is versioned in
`PRAGMA user_version` and migrated at start; a database written by a newer soulseerr is
refused.

**Back up `backup/soulseerr.db`, not `soulseerr.db`.** soulseerr writes a consistent copy
(`VACUUM INTO`) at start and every six hours. The login's own state, `auth/`, is separate
and is authy's.

## Login and roles

The login is [authy](https://github.com/Miista/authy), the same as Reaparr: on by default.
With no `SOULSEERR_OIDC_*` set, the first visitor creates a local account (an admin). With
them set, the identity provider signs people in and **setup stays closed**;
`SOULSEERR_LOCAL_ENABLED=true` keeps the local account as a way in when the provider is
down. `/healthz` is open; everything else needs a sign-in. Sessions last 12 hours.

| Variable | Meaning |
|---|---|
| `SOULSEERR_AUTH_DISABLED` | `true`: no login at all, and **everyone who can reach the port is an admin**. For loopback or a proxy that authenticates for it. |
| `SOULSEERR_OIDC_ISSUER`, `_CLIENT_ID`, `_CLIENT_SECRET`, `_BASE_URL` | Single sign-on, all four together. Redirect URI `<BASE_URL>/auth/callback`, scopes `openid profile email groups`. |
| `SOULSEERR_LOCAL_ENABLED` | The local account is on exactly when OIDC is off, unless this says otherwise. |
| `SOULSEERR_ROLE_ADMIN_GROUP` | The provider group whose members are **admins** |
| `SOULSEERR_ROLE_USER_GROUP` | If set, the only way in besides the admin group. Unset: anyone the provider lets sign in is a user. |

| Role | From | May |
|---|---|---|
| none | signed in, not in the groups | see a "no access" page, nothing else |
| user | the user group | search, open albums, and **ask for** albums, tracks and playlists (it waits for an approver) |
| approver | a user an admin has made an approver | also **approve or decline** requests; their own requests go straight to SoulSync |
| admin | the admin group, or the local account | also the settings, the approvers and the SoulSync profile links |

Roles are enforced on the server for every route, never by hiding buttons. Group names
are read when someone signs in, so a change of group takes effect at their next sign-in.

Every write refuses a call without an `X-Soulseerr` header and any browser request marked
cross-site. Everything that reaches an upstream URL is validated first: album and
recording IDs must be lowercase UUIDs, cover sizes are 250 or 500, and a cover redirect
may only go to `images.lidarr.audio`, `coverartarchive.org` or `archive.org`.

## Development

```sh
go test ./... -race
SOULSEERR_DATA_DIR=/tmp/soulseerr \
SOULSEERR_SETTING_MUSICBRAINZ_CONTACT=https://example.org/you \
SOULSEERR_SETTING_SOULSYNC_URL=http://127.0.0.1:8008 \
SOULSEERR_SETTING_SOULSYNC_API_KEY=sk_... \
go run .          # http://127.0.0.1:8768
```

The frontend is embedded into the binary, so restart `go run` after changing anything
under `web/static`.

Layout:

- `internal/musicbrainz` — release-group and artist search, one request per second
- `internal/lidarrmeta` — an album, its editions and tracks, from the metadata service
- `internal/coverart` — cover images and artist photos through the image CDN
- `internal/soulsync` — SoulSync: playlists, wishlist, profiles, library check, the key check
- `internal/catalog` — search, albums and artists, with what is in the library; degrades when a source is missing
- `internal/db` — the SQLite database: opening, versioned migrations, backup copy
- `internal/users` — who has signed in, approvers, SoulSync profile links
- `internal/auth` — groups and the approver flag to a role
- `internal/requests` — the request records and the approval flow
- `internal/notify` — ntfy: settings, the shared channel, each person's topic
- `internal/issues` — what is wrong, for the Issues page
- `internal/settings` — the env-over-page convention and its locks
- `internal/api` — HTTP handlers
- `web/static` — the petite-vue frontend

petite-vue is vendored at `web/static/vendor/petite-vue.iife.js` (sha256
`774bb8e88b09936246a57f0dfed88a375258a8235b893561c96880411dabc4d5`), and Geist is
self-hosted under `web/static/vendor/fonts` (OFL-1.1, licence included). One petite-vue
quirk: a `v-if` cannot be a direct child of `<template v-if>`, so wrap in a real element.

### Image

The binary is cross-compiled with Go and copied into a distroless image. CI does exactly
this, then starts the image and checks that it becomes healthy and does not run as root
before anything is published:

```sh
VERSION=0.0.0-local
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" -o dist/linux/$arch/soulseerr .
done
docker build --build-arg TARGETARCH=arm64 -t soulseerr:local .   # arm64, or amd64
```

CI also runs `govulncheck`, and Dependabot proposes updates to the Go modules, the
actions and the base image.
