<div align="center">

<img src="assets/appicon.png" width="128" alt="DBuddy" style="image-rendering: pixelated">

# DBuddy

**A digging companion for record collectors and DJs.**<br>
Discogs, Bandcamp, cosine.club and Soulseek in one window: find a record, hear it, see what sounds like it, want it, download it.

[![Release](https://img.shields.io/github/v/release/amstrd-cpc/DBuddy?style=for-the-badge&color=5fae2b&label=release)](https://github.com/amstrd-cpc/DBuddy/releases/latest)
[![Downloads](https://img.shields.io/github/downloads/amstrd-cpc/DBuddy/total?style=for-the-badge&color=3a8619)](https://github.com/amstrd-cpc/DBuddy/releases)
[![License](https://img.shields.io/github/license/amstrd-cpc/DBuddy?style=for-the-badge&color=blue)](LICENSE)
[![Stars](https://img.shields.io/github/stars/amstrd-cpc/DBuddy?style=for-the-badge&color=f5c542)](https://github.com/amstrd-cpc/DBuddy/stargazers)
<br>
![Windows](https://img.shields.io/badge/Windows-10%20%7C%2011-0078D6?style=flat-square&logo=windows&logoColor=white)
![Go](https://img.shields.io/badge/Go-Wails%20v3-00ADD8?style=flat-square&logo=go&logoColor=white)
![Languages](https://img.shields.io/badge/UI-English%20%7C%20Русский-93d553?style=flat-square)

<a href="#-features">Features</a> •
<a href="#-install">Install</a> •
<a href="#-first-run">First run</a> •
<a href="#-soulseek">Soulseek</a> •
<a href="#-build-from-source">Build</a> •
<a href="docs/DEVELOPMENT.md">Developer notes</a>

<br>

<a href="https://ko-fi.com/laborantsoftworks"><img src="https://ko-fi.com/img/githubbutton_sm.svg" alt="Support me on Ko-fi"></a>
</div>

---

<p align="center"><img src="docs/screenshots/dig.png" alt="The Dig feed: recommendations grouped by genre, each with the record from your library that led to it" width="900"></p>

## ✨ Features

<table>
<tr>
<td width="50%" valign="top">

### 🎛️ Dig
- **A feed built from your own records.** Your Discogs and Bandcamp wantlists and collections go in; tracks that sound like them come out, from cosine.club and Bandcamp's "you may also like".
- **Grouped by genre**, split into styles when you want to narrow it down. Every pick says which of your records it came from.
- **Wantlist counts more** than the collection, and what you skip or want steers the feed.
- **Radio mode** plays the feed from the start of each track. One key to want, wishlist, save, search Soulseek or skip.

### 🔎 Search
- **Discogs search** from the toolbar, with labels, catalogue numbers, formats and a vinyl-only filter.
- Next to every release: open it on Discogs, find it on Bandcamp, **≈ similar tracks** on cosine.club, **W** to the Discogs wantlist, **♡** to the Bandcamp wishlist.
- The ≈ button is everywhere a track is: Dig, search, playlists, library and pasted tracklists.

</td>
<td width="50%" valign="top">

### 💾 Soulseek
- **Built in.** DBuddy downloads and runs the Soulseek client for you; all it needs is a username and password.
- Or point it at **your own slskd server**, and have finished files copied home over a network folder, HTTP or SFTP.
- **Shared folders** like in Nicotine+ or SoulseekQt: add a folder (with the name others see), remove it, rescan.
- Search buttons send **clean queries** (no "Original Mix", brackets or "feat.") and rank the files that match your track.

### 📼 Playlists and library
- **Playlists** for a set or a night: save tracks from anywhere, reorder, add notes.
- **Download all**: confident matches go straight to the queue, lossless first with MP3 320 as a fallback; when in doubt you pick.
- **Export** a playlist to a folder with an .m3u, ready for the USB stick.
- **Tracklist player**: paste any tracklist and play it through YouTube, SoundCloud or Bandcamp.
- **Library** of everything synced from Discogs and Bandcamp, with genres, labels and years.

</td>
</tr>
</table>

<table>
<tr>
<td width="50%"><img src="docs/screenshots/search.png" alt="Discogs search with Bandcamp, similar, want and wishlist buttons on every release"></td>
<td width="50%"><img src="docs/screenshots/soulseek.png" alt="Soulseek search results ranked by quality, with the download queue below"></td>
</tr>
<tr>
<td width="50%"><img src="docs/screenshots/playlists.png" alt="A playlist ready for Download all"></td>
<td width="50%"><img src="docs/screenshots/library.png" alt="The library synced from Discogs and Bandcamp"></td>
</tr>
</table>

## 📦 Install

1. Download **`dbuddy-amd64-installer.exe`** from the [latest release](https://github.com/amstrd-cpc/DBuddy/releases/latest).
2. Run it. It installs for your user only, so no administrator rights are needed.
3. Start DBuddy from the Start menu.

Windows 10 or 11 (64-bit). The installer adds Microsoft WebView2 if it is missing. yt-dlp and the Soulseek client are downloaded on first use and kept up to date.

> [!NOTE]
> The installer is not code-signed yet, so Windows SmartScreen may warn about it. Choose **More info → Run anyway**.

## 🚀 First run

A short setup assistant walks through everything. Every step can be skipped and changed later in **Settings**.

| Step | What you need | What it gives you |
|---|---|---|
| **Discogs** | A personal token from [discogs.com/settings/developers](https://www.discogs.com/settings/developers) | Wantlist and collection sync, search, W button |
| **Bandcamp** | Your normal Bandcamp sign-in, inside the app | Collection and wishlist sync, ♡ button, previews |
| **cosine.club** | A free API key from [cosine.club/account/api](https://cosine.club/account/api) | Similar tracks and most of the Dig feed |
| **Soulseek** | Any free username and a password | Search and downloads |
| **Shared folders** | Folders with music you are happy to share | Other users will let you download from them |

The interface is in English or Russian (**Settings → General**).

## 🎚️ Soulseek

**Built-in (recommended).** DBuddy fetches [slskd](https://github.com/slskd/slskd) from its official releases and runs it in the background, listening on this computer only. Downloads go straight into the folder you choose (`Music\DBuddy` by default). If you do not have a Soulseek account yet, pick a name and a password: the account is created the first time you sign in. Signing in with the same name in another client signs you out here.

**Your own slskd server.** For people who already run slskd on a NAS or home server: enter its address and API key, then choose how finished files get to this computer (a network folder, HTTP, or SFTP with an SSH key). Copied files can be removed from the server automatically.

**Port.** Downloads work without it, but more people can reach you if TCP port **50300** is forwarded on your router (the port can be changed in Settings).

**Shared folders** are managed in **Settings → Soulseek**. Many Soulseek users only let you download if you share something back, so share what you can.

## 🔒 Your data

- Everything stays on your computer: the library, playlists and settings live in `%APPDATA%\DBuddy`.
- Tokens, keys and passwords are kept in **Windows Credential Manager**, never in plain files.
- Your Bandcamp password goes only to Bandcamp; DBuddy keeps the signed-in session.
- DBuddy talks to Discogs, Bandcamp, cosine.club, YouTube, SoundCloud, the Soulseek network and GitHub (for yt-dlp and slskd updates), and to nothing else.

## 🛠️ Build from source

Requirements: [Go 1.26+](https://go.dev/dl/) and [Node.js LTS](https://nodejs.org/) on Windows.

```powershell
git clone https://github.com/amstrd-cpc/DBuddy.git
cd DBuddy
powershell -ExecutionPolicy Bypass -File build.ps1 -Run        # build and start
powershell -ExecutionPolicy Bypass -File build.ps1 -Installer  # also build the installer
```

`build.ps1` installs the Wails CLI, sets up the build scaffolding, builds `bin\dbuddy.exe` and, with `-Installer`, the NSIS installer (it installs NSIS through winget if needed). Tests:

```powershell
go test ./internal/...
```

How the parts work (sync, recommendations, Soulseek, file delivery) is described in [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).

## 🙏 Built on

[Wails](https://wails.io) · [slskd](https://github.com/slskd/slskd) · [yt-dlp](https://github.com/yt-dlp/yt-dlp) · [cosine.club](https://cosine.club) · [Discogs API](https://www.discogs.com/developers) · [go-sqlite3](https://github.com/ncruces/go-sqlite3) · [pkg/sftp](https://github.com/pkg/sftp)

## ☕ Support

DBuddy is free. If it found you a record you would have missed, you can say thanks:

<a href="https://ko-fi.com/laborantsoftworks"><img src="https://ko-fi.com/img/githubbutton_sm.svg" alt="Support me on Ko-fi"></a>
<a href="https://github.com/sponsors/amstrd-cpc"><img src="https://img.shields.io/badge/Sponsor-GitHub-ea4aaa?style=for-the-badge&logo=githubsponsors&logoColor=white" alt="GitHub Sponsors" height="36"></a>

## 📜 License

DBuddy is free software under the [GNU General Public License v3.0](LICENSE).<br>
slskd is downloaded from its own releases and runs as a separate program under its own license (AGPL-3.0).<br>
Discogs, Bandcamp, Soulseek, cosine.club, YouTube and SoundCloud are trademarks of their owners; this project is not affiliated with them. Use it to find music you will buy, and respect the people who share theirs.

<div align="center">

Made by <a href="https://github.com/amstrd-cpc">Erik Muradian</a> · <a href="https://www.instagram.com/amstrd_cpc">@amstrd_cpc</a>

</div>
