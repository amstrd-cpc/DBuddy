package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

const AppName = "DBuddy"
const UA = "DBuddy/1.0 (+desktop)"

// DataDir is %APPDATA%\DBuddy on Windows and ~/.config/DBuddy elsewhere.
func DataDir() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	d := filepath.Join(base, AppName)
	if _, err := os.Stat(d); os.IsNotExist(err) {
		// first run after the rename: take over the old Tracklist folder
		old := filepath.Join(base, "Tracklist")
		if _, err := os.Stat(old); err == nil && os.Rename(old, d) == nil {
			os.Rename(filepath.Join(d, "tracklist.db"), filepath.Join(d, "dbuddy.db"))
			os.Rename(filepath.Join(d, "tracklist.db-wal"), filepath.Join(d, "dbuddy.db-wal"))
			os.Rename(filepath.Join(d, "tracklist.db-shm"), filepath.Join(d, "dbuddy.db-shm"))
		}
	}
	_ = os.MkdirAll(d, 0o755)
	return d
}

type DB struct{ *sql.DB }

var migrations = []string{
	// 1: base schema
	`CREATE TABLE kv(key TEXT PRIMARY KEY, value TEXT NOT NULL);
	 CREATE TABLE track_cache(raw TEXT PRIMARY KEY, hit TEXT, updated_at INTEGER NOT NULL);
	 CREATE TABLE releases(
		id INTEGER PRIMARY KEY,
		artist TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL DEFAULT '',
		match_key TEXT NOT NULL,
		year INTEGER,
		label TEXT,
		art_url TEXT,
		discogs_id INTEGER UNIQUE,
		bandcamp_key TEXT UNIQUE,
		bandcamp_url TEXT,
		bandcamp_type TEXT,
		created_at INTEGER NOT NULL);
	 CREATE INDEX releases_match ON releases(match_key);
	 CREATE TABLE entries(
		release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
		source TEXT NOT NULL,      -- discogs | bandcamp
		list TEXT NOT NULL,        -- want | collection
		hidden INTEGER NOT NULL DEFAULT 0,
		added_at INTEGER,
		synced_at INTEGER NOT NULL,
		PRIMARY KEY(release_id, source, list));
	 CREATE INDEX entries_source ON entries(source, synced_at);
	 CREATE TABLE sync_state(
		source TEXT PRIMARY KEY,
		account TEXT,
		synced_at INTEGER,
		count INTEGER,
		error TEXT);`,
	// 2: files DBuddy asked slskd to download and has to bring to this computer
	`CREATE TABLE slsk_jobs(
		username TEXT NOT NULL,
		filename TEXT NOT NULL,
		size INTEGER NOT NULL,
		state TEXT NOT NULL,       -- waiting | fetching | done | failed
		rel_path TEXT,
		local_path TEXT,
		error TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY(username, filename));`,
	// 3: genres, release tracks, recommendations, playlists
	`ALTER TABLE releases ADD COLUMN genres TEXT;       -- JSON array of DBuddy genres
	 ALTER TABLE releases ADD COLUMN styles TEXT;       -- JSON array of styles
	 ALTER TABLE releases ADD COLUMN tags TEXT;         -- JSON array of raw Bandcamp tags
	 ALTER TABLE releases ADD COLUMN cosine_at INTEGER; -- when the release was looked up on cosine.club
	 ALTER TABLE releases ADD COLUMN bc_page_at INTEGER;-- when the Bandcamp page was read
	 CREATE TABLE release_tracks(
		release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
		cosine_id TEXT NOT NULL,
		name TEXT NOT NULL,
		PRIMARY KEY(release_id, cosine_id));
	 CREATE TABLE bc_page_recs(
		release_id INTEGER NOT NULL REFERENCES releases(id) ON DELETE CASCADE,
		url TEXT NOT NULL,
		artist TEXT, title TEXT, art_url TEXT,
		position INTEGER,
		PRIMARY KEY(release_id, url));
	 CREATE TABLE recs(
		key TEXT PRIMARY KEY,           -- c:<cosine id> | b:<bandcamp url>
		kind TEXT NOT NULL,             -- track | release
		source TEXT NOT NULL,           -- cosine | bandcamp
		artist TEXT, title TEXT, name TEXT,
		video_id TEXT, url TEXT, art_url TEXT,
		discogs_id INTEGER, bandcamp_url TEXT,
		genre TEXT, style TEXT,
		score REAL NOT NULL DEFAULT 0,
		reasons TEXT,                   -- JSON: up to 3 seed releases
		state TEXT NOT NULL DEFAULT 'new', -- new | seen | dismissed | wanted | saved
		run_at INTEGER,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL);
	 CREATE INDEX recs_state ON recs(state, genre);
	 CREATE TABLE rec_seeds(
		rec_key TEXT NOT NULL,
		release_id INTEGER NOT NULL,
		PRIMARY KEY(rec_key, release_id));
	 CREATE TABLE playlists(
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		grp TEXT,
		color TEXT,
		event_date TEXT,
		position INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL);
	 CREATE TABLE playlist_items(
		id INTEGER PRIMARY KEY,
		playlist_id INTEGER NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,
		position INTEGER NOT NULL,
		raw TEXT NOT NULL,
		hit TEXT,                       -- JSON Hit to play it
		rec_key TEXT,
		slsk_user TEXT, slsk_file TEXT, slsk_size INTEGER,
		state TEXT NOT NULL DEFAULT 'saved', -- saved | searching | choose | queued | notfound | failed
		candidates TEXT,                -- JSON []SlskResult when a choice is needed
		note TEXT,
		error TEXT,
		created_at INTEGER NOT NULL);
	 CREATE INDEX playlist_items_pl ON playlist_items(playlist_id, position);`,
	// 4: links submitted to cosine.club for analysis
	`CREATE TABLE cosine_links(
		url TEXT PRIMARY KEY,
		batch_id TEXT,
		status TEXT NOT NULL,       -- pending | in_catalog | analyzed | failed | invalid | refused | unknown
		track_ids TEXT,             -- JSON array of cosine track ids
		submission_ids TEXT,        -- JSON array of submission ids (analyzed, no catalog match)
		reason TEXT,
		retry_at INTEGER,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL);`,
}

func OpenDB(path string) (*DB, error) {
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(wal)&_pragma=foreign_keys(1)&_pragma=synchronous(normal)"
	sdb, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db := &DB{sdb}
	if err := db.migrate(); err != nil {
		sdb.Close()
		return nil, err
	}
	db.migrateSecrets()
	return db, nil
}

func (db *DB) migrate() error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// ---------- settings ----------

func (db *DB) Cfg(key string) string {
	if secretKeys[key] {
		v, err := secretGet(key)
		if err != nil {
			log.Printf("secrets: read %s: %v", key, err)
		}
		return v
	}
	var v string
	db.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&v)
	return v
}

func (db *DB) SetCfg(key, value string) error {
	if secretKeys[key] {
		if err := secretSet(key, value); err != nil {
			return uerr("secret_store", err)
		}
		return nil
	}
	_, err := db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---------- per-track search cache ----------

// CachedHit: found=false means never searched; hit=nil with found=true means searched, nothing found.
func (db *DB) CachedHit(raw string) (hit *Hit, found bool) {
	var s sql.NullString
	if err := db.QueryRow(`SELECT hit FROM track_cache WHERE raw=?`, raw).Scan(&s); err != nil {
		return nil, false
	}
	if !s.Valid {
		return nil, true
	}
	var h Hit
	if json.Unmarshal([]byte(s.String), &h) != nil {
		return nil, false
	}
	return &h, true
}

func (db *DB) SetCachedHit(raw string, hit *Hit) error {
	var s any
	if hit != nil {
		b, _ := json.Marshal(hit)
		s = string(b)
	}
	_, err := db.Exec(`INSERT INTO track_cache(raw,hit,updated_at) VALUES(?,?,?)
		ON CONFLICT(raw) DO UPDATE SET hit=excluded.hit, updated_at=excluded.updated_at`, raw, s, time.Now().Unix())
	return err
}

// ---------- releases and lists ----------

var discogsSuffix = regexp.MustCompile(`\s*\(\d+\)$`)

// MatchKey is the key used to merge the same release coming from different services.
func MatchKey(artist, title string) string {
	artist = discogsSuffix.ReplaceAllString(strings.TrimSpace(artist), "")
	return Norm(artist) + "|" + Norm(title)
}

type ReleaseIn struct {
	Artist, Title string
	Year          int
	Label, ArtURL string
	DiscogsID     int
	BandcampKey   string // "a123" | "t456"
	BandcampURL   string
	BandcampType  string
	Genres        []string
	Styles        []string
}

func nz[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// UpsertRelease finds a release by service id, then by artist|title among rows not yet
// linked to that service, otherwise inserts a new one. Empty fields are filled in.
func UpsertRelease(tx *sql.Tx, r ReleaseIn) (int64, error) {
	key := MatchKey(r.Artist, r.Title)
	var id int64
	var err error
	switch {
	case r.DiscogsID != 0:
		err = tx.QueryRow(`SELECT id FROM releases WHERE discogs_id=?`, r.DiscogsID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRow(`SELECT id FROM releases WHERE match_key=? AND discogs_id IS NULL ORDER BY id LIMIT 1`, key).Scan(&id)
		}
	case r.BandcampKey != "":
		err = tx.QueryRow(`SELECT id FROM releases WHERE bandcamp_key=?`, r.BandcampKey).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRow(`SELECT id FROM releases WHERE match_key=? AND bandcamp_key IS NULL ORDER BY id LIMIT 1`, key).Scan(&id)
		}
	default:
		return 0, errors.New("release has neither a Discogs id nor a Bandcamp id")
	}
	if errors.Is(err, sql.ErrNoRows) {
		res, err := tx.Exec(`INSERT INTO releases(artist,title,match_key,year,label,art_url,discogs_id,bandcamp_key,bandcamp_url,bandcamp_type,genres,styles,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.Artist, r.Title, key, nz(r.Year), nz(r.Label), nz(r.ArtURL), nz(r.DiscogsID),
			nz(r.BandcampKey), nz(r.BandcampURL), nz(r.BandcampType), jsonList(r.Genres), jsonList(r.Styles), time.Now().Unix())
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	if err != nil {
		return 0, err
	}
	// Discogs genres win over Bandcamp tags, so they overwrite; tags only fill empty fields
	genreSQL := `genres=COALESCE(genres,?), styles=COALESCE(styles,?)`
	if r.DiscogsID != 0 {
		genreSQL = `genres=COALESCE(?,genres), styles=COALESCE(?,styles)`
	}
	_, err = tx.Exec(`UPDATE releases SET
		year=COALESCE(year,?), label=COALESCE(label,?), art_url=COALESCE(art_url,?),
		discogs_id=COALESCE(discogs_id,?), bandcamp_key=COALESCE(bandcamp_key,?),
		bandcamp_url=COALESCE(?,bandcamp_url), bandcamp_type=COALESCE(?,bandcamp_type), `+genreSQL+`
		WHERE id=?`,
		nz(r.Year), nz(r.Label), nz(r.ArtURL), nz(r.DiscogsID), nz(r.BandcampKey),
		nz(r.BandcampURL), nz(r.BandcampType), jsonList(r.Genres), jsonList(r.Styles), id)
	return id, err
}

func PutEntry(tx *sql.Tx, relID int64, source, list string, hidden bool, added time.Time, syncedAt int64) error {
	var a any
	if !added.IsZero() {
		a = added.Unix()
	}
	h := 0
	if hidden {
		h = 1
	}
	_, err := tx.Exec(`INSERT INTO entries(release_id,source,list,hidden,added_at,synced_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(release_id,source,list) DO UPDATE SET hidden=excluded.hidden,
		added_at=COALESCE(excluded.added_at,entries.added_at), synced_at=excluded.synced_at`,
		relID, source, list, h, a, syncedAt)
	return err
}

// FinishSync drops entries missing from a full sync, then orphaned releases.
func (db *DB) FinishSync(source string, startedAt int64, account string) (int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM entries WHERE source=? AND synced_at<?`, source, startedAt); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM releases WHERE id NOT IN (SELECT release_id FROM entries)`); err != nil {
		return 0, err
	}
	var n int
	tx.QueryRow(`SELECT count(*) FROM entries WHERE source=?`, source).Scan(&n)
	if _, err := tx.Exec(`INSERT INTO sync_state(source,account,synced_at,count,error) VALUES(?,?,?,?,NULL)
		ON CONFLICT(source) DO UPDATE SET account=excluded.account, synced_at=excluded.synced_at, count=excluded.count, error=NULL`,
		source, account, time.Now().Unix(), n); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func (db *DB) SyncFailed(source string, e error) {
	db.Exec(`INSERT INTO sync_state(source,error) VALUES(?,?) ON CONFLICT(source) DO UPDATE SET error=excluded.error`, source, e.Error())
}

// LinkDiscogs attaches a Discogs release to a library row. If another row already has that
// Discogs id, the two rows are merged.
func (db *DB) LinkDiscogs(relID int64, discogsID int) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var other int64
	err = tx.QueryRow(`SELECT id FROM releases WHERE discogs_id=?`, discogsID).Scan(&other)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.Exec(`UPDATE releases SET discogs_id=? WHERE id=?`, discogsID, relID); err != nil {
			return 0, err
		}
		return relID, tx.Commit()
	case err != nil:
		return 0, err
	case other == relID:
		return relID, tx.Commit()
	}
	// merge relID into other: copy its fields and entries, delete it, then fill other
	var bk, bu, bt, art sql.NullString
	if err := tx.QueryRow(`SELECT bandcamp_key, bandcamp_url, bandcamp_type, art_url FROM releases WHERE id=?`, relID).
		Scan(&bk, &bu, &bt, &art); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO entries(release_id,source,list,hidden,added_at,synced_at)
		SELECT ?,source,list,hidden,added_at,synced_at FROM entries WHERE release_id=?`, other, relID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM releases WHERE id=?`, relID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE releases SET bandcamp_key=COALESCE(bandcamp_key,?), bandcamp_url=COALESCE(bandcamp_url,?),
		bandcamp_type=COALESCE(bandcamp_type,?), art_url=COALESCE(art_url,?) WHERE id=?`,
		bk, bu, bt, art, other); err != nil {
		return 0, err
	}
	return other, tx.Commit()
}

type LibEntry struct {
	Source  string `json:"source"`
	List    string `json:"list"`
	Hidden  bool   `json:"hidden,omitempty"`
	AddedAt int64  `json:"added_at,omitempty"`
}

type LibRelease struct {
	ID           int64      `json:"id"`
	Artist       string     `json:"artist"`
	Title        string     `json:"title"`
	Year         int        `json:"year,omitempty"`
	Label        string     `json:"label,omitempty"`
	ArtURL       string     `json:"art_url,omitempty"`
	DiscogsID    int        `json:"discogs_id,omitempty"`
	BandcampURL  string     `json:"bandcamp_url,omitempty"`
	BandcampType string     `json:"bandcamp_type,omitempty"`
	Genres       []string   `json:"genres,omitempty"`
	Styles       []string   `json:"styles,omitempty"`
	AddedAt      int64      `json:"added_at,omitempty"`
	Entries      []LibEntry `json:"entries"`
}

func (db *DB) Library() ([]LibRelease, error) {
	rows, err := db.Query(`SELECT r.id, r.artist, r.title, COALESCE(r.year,0), COALESCE(r.label,''), COALESCE(r.art_url,''),
		COALESCE(r.discogs_id,0), COALESCE(r.bandcamp_url,''), COALESCE(r.bandcamp_type,''),
		COALESCE(r.genres,''), COALESCE(r.styles,''),
		e.source, e.list, e.hidden, COALESCE(e.added_at,0)
		FROM releases r JOIN entries e ON e.release_id=r.id
		ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LibRelease
	idx := map[int64]int{}
	for rows.Next() {
		var r LibRelease
		var e LibEntry
		var g, st string
		if err := rows.Scan(&r.ID, &r.Artist, &r.Title, &r.Year, &r.Label, &r.ArtURL, &r.DiscogsID,
			&r.BandcampURL, &r.BandcampType, &g, &st, &e.Source, &e.List, &e.Hidden, &e.AddedAt); err != nil {
			return nil, err
		}
		r.Genres, r.Styles = parseList(g), parseList(st)
		i, ok := idx[r.ID]
		if !ok {
			idx[r.ID] = len(out)
			out = append(out, r)
			i = len(out) - 1
		}
		out[i].Entries = append(out[i].Entries, e)
		if e.AddedAt > out[i].AddedAt {
			out[i].AddedAt = e.AddedAt
		}
	}
	return out, rows.Err()
}

func (db *DB) ReleaseByID(id int64) (*LibRelease, error) {
	var r LibRelease
	err := db.QueryRow(`SELECT id, artist, title, COALESCE(year,0), COALESCE(label,''), COALESCE(art_url,''),
		COALESCE(discogs_id,0), COALESCE(bandcamp_url,''), COALESCE(bandcamp_type,'') FROM releases WHERE id=?`, id).
		Scan(&r.ID, &r.Artist, &r.Title, &r.Year, &r.Label, &r.ArtURL, &r.DiscogsID, &r.BandcampURL, &r.BandcampType)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

type SyncInfo struct {
	Account  string `json:"account,omitempty"`
	SyncedAt int64  `json:"synced_at,omitempty"`
	Count    int    `json:"count"`
	Error    string `json:"error,omitempty"`
}

func (db *DB) SyncInfo(source string) SyncInfo {
	var s SyncInfo
	var acc, er sql.NullString
	var at, n sql.NullInt64
	db.QueryRow(`SELECT account, synced_at, count, error FROM sync_state WHERE source=?`, source).Scan(&acc, &at, &n, &er)
	s.Account, s.SyncedAt, s.Count, s.Error = acc.String, at.Int64, int(n.Int64), er.String
	return s
}

// ImportLegacy moves config.json and cache.json of the first version into the database (once).
func (db *DB) ImportLegacy(dir string) {
	if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			for k, v := range m {
				if s, ok := v.(string); ok && db.Cfg(k) == "" {
					db.SetCfg(k, s)
				}
			}
		}
		os.Rename(filepath.Join(dir, "config.json"), filepath.Join(dir, "config.json.bak"))
		log.Printf("moved config.json into the database")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cache.json")); err == nil {
		var m map[string]*Hit
		if json.Unmarshal(b, &m) == nil {
			for k, h := range m {
				db.SetCachedHit(k, h)
			}
		}
		os.Rename(filepath.Join(dir, "cache.json"), filepath.Join(dir, "cache.json.bak"))
		log.Printf("moved cache.json into the database (%d entries)", len(m))
	}
}
