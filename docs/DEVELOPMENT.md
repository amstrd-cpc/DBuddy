# DBuddy: developer notes


## Tabs

- **Dig**: recommendations by genre and style, with the release that led to each one. "Radio"
  plays the feed in order; keys: → next, W wantlist, B Bandcamp wishlist, P last playlist,
  S Soulseek, X not for me. Sources: cosine.club (`/links/lookup` maps library releases to
  tracks, `/tracks/match` returns similar ones) and the "you may also like" block of Bandcamp
  release pages. Wantlist/wishlist seeds weigh twice as much as collection ones; "want" and
  "not for me" feed back into the ranking.
- **Playlists**: add from any tab with "+". "Download all" looks each track up on Soulseek:
  a confident match (lossless, MP3 320 as a fallback, free or short queue) is queued, a doubtful
  one waits for a choice among up to 5 candidates. "Export folder" writes numbered links (or
  copies) of the downloaded files, an .m3u and a .txt to `<downloads>\Playlists\<name>`.
- **Tracklist**, **Library** (now with a genre filter), **Soulseek** as before.

Genres: Discogs genres with metal split out of Rock, plus Bandcamp tags mapped onto the same
list; styles come from Discogs styles or Bandcamp tags.

## Build

    powershell -ExecutionPolicy Bypass -File build.ps1 -Run     # Windows
    ./build.sh --run                                            # macOS, Linux

`build.ps1 -Installer` also builds the NSIS installer; `build.sh --package` builds the universal
macOS app (.app, .dmg, .zip) or the Linux .deb and AppImage. `DBUDDY_VERSION=1.2.0` stamps a
version into the app metadata. On the first run either script
copies the Wails scaffolding (Taskfile.yml, build\, vite config) from a fresh template. Our own
files are main.go, internal\core\*, frontend\index.html and frontend\public\bclaunch.html.

Core tests: `go test ./internal/...`

## Icon and installer

`assets\appicon.png` and `assets\icon.ico` are a pixel icon: 16/24/32/48 px are drawn at their
own size, bigger sizes are the 48 px one scaled up by whole pixels. They are copied into the Wails
`build` folder on every build, so the exe, the window and the installer use them.
`build.ps1 -Installer` finds NSIS (or installs it with winget) and builds a per-user installer that
needs no administrator rights: `bin\*installer*.exe`.

## Releases

`.github/workflows/release.yml` runs when a release is published (or a `v*` tag is pushed): it
builds on Windows, macOS (universal) and Ubuntu 24.04 (GTK 4, WebKitGTK 6.0) and attaches the
installer, .dmg/.zip, .deb and AppImage to the release. `ci.yml` vets for all three systems and
runs the tests on every push to main.

## Platform notes

- Secrets: Credential Manager (Windows), Keychain (macOS), Secret Service via go-keyring (Linux;
  without one, a 0600 `secrets.json` in the data folder).
- Window: frameless with our own title bar on Windows and Linux; on macOS our title bar sits under
  the system's traffic lights (`MacTitleBarHidden`).
- Bandcamp pages post to Go through `chrome.webview` (WebView2) or `webkit.messageHandlers.external`
  (WebKit); the origin check is the same.
- yt-dlp: the standalone build for each system (`yt-dlp.exe`, `yt-dlp_macos`, `yt-dlp_linux`).
- Built-in slskd: a job object ends it with DBuddy on Windows; elsewhere a pid file lets the next
  start stop one left behind by a crash.

## Data

`%APPDATA%\DBuddy` on Windows, `~/Library/Application Support/DBuddy` on macOS, `~/.config/DBuddy`
on Linux (an existing `%APPDATA%\Tracklist` folder is taken over on first start):
- `dbuddy.db`: SQLite with settings, the search cache, the library and delivery jobs
- `app.log`, `yt-dlp.exe`, `webview\` (WebView2 profile: localStorage, YouTube cookies, Bandcamp session)

Credentials (Discogs token, cosine key, slskd key, HTTP and SFTP passwords, Soulseek password)
are kept in the system's credential store as `DBuddy/<name>`, never in the database.

## Interface language

English by default; Russian can be chosen in Settings. Backend errors carry a code
(`{code, args, detail}`) that the UI translates; upstream error text is shown as is.

## Bandcamp

A hidden bandcamp.com window lives in the background (core/bandcamp.go). It is shown only when
Bandcamp asks you to sign in; closing it just hides it. Scripts run on bandcamp.com pages
themselves, so the browser attaches the session cookie; neither the password nor the cookie
reaches the app. It syncs the collection, wishlist and hidden items
(`/api/fan/2/collection_summary`, `/api/fancollection/1/*_items`) at startup and every 6 hours,
and adds releases to the wishlist (`/collect_item_cb` on the release page). Public release
pages (tags, tracks, previews, recommendations) are read by Go directly.

Settings → Diagnostics shows the raw answers of Bandcamp, cosine.club and slskd.

## Setup assistant

A new install opens a short assistant: language, Discogs token, Bandcamp sign-in, cosine.club key,
Soulseek and shared folders. Every step can be skipped; Settings → General runs it again.

## Soulseek

Settings → Soulseek → Client:
- **Built-in** (default for new installs): DBuddy downloads slskd (github.com/slskd/slskd, AGPL-3.0)
  from its GitHub releases on first use into `%APPDATA%\DBuddy\slskd`, checks for a newer release
  once a day, and runs it hidden, listening on 127.0.0.1 only with a fresh API key each start.
  It stops with DBuddy (on Windows a job object also covers crashes). Only the Soulseek username and
  password are needed (the password is kept in the credential store and handed over through the
  environment, never written to slskd.yml). Downloads go straight into the chosen folder.
  The listening port (default 50300, TCP) helps if forwarded on the router but is not required.
- **My own slskd server**: address and API key (slskd.yml: web.authentication.api_keys), plus the
  delivery options below.

Shared folders are managed in the same section, like in Nicotine+ or SoulseekQt: add a folder
(optionally with the name other users see), remove it, rescan. The built-in client gets them in its
slskd.yml, which slskd reloads. For a server, editing needs `remote_configuration: true` in the
server's slskd.yml; without it the list is shown read-only.

Search and the download queue use the slskd REST API.

With your own server, finished downloads land on the slskd machine. "Downloads to this computer" decides what happens next:
- **Keep on the slskd machine**: nothing.
- **Folder**: the slskd downloads folder is a path here (same PC, network share, mapped drive).
  "Use files where they are" skips copying, which suits running DBuddy next to slskd.
- **HTTP(S)**: any file server pointed at the downloads folder, for example
  `tailscale serve --bg --set-path /downloads /srv/slskd/downloads`, Caddy, nginx or a NAS web share.
  Optional basic auth.
- **SFTP**: reads the folder over SSH, using an SSH agent, a key file or a password.
  The server key is trusted on first use and checked afterwards.

DBuddy finds each finished file through the slskd Files API, copies it into the destination folder,
checks the size and, unless switched off, deletes it from the slskd machine.

## Window

The window is frameless; dragging and resizing come from `@wailsio/runtime` (imported in
index.html). If the window misbehaves, enable "Use the system window frame" in Settings and restart.
