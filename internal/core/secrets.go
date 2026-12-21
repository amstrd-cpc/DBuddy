package core

import "log"

// Keys that hold credentials. They never touch the database on Windows: Cfg/SetCfg route
// them to the OS secret store (Windows Credential Manager), under "DBuddy/<key>".
var secretKeys = set("discogs_token", "cosine_key", "slskd_key", "xfer_http_pass", "xfer_sftp_secret", "slsk_password")

const secretPrefix = "DBuddy/"

// migrateSecrets moves credentials that an older version kept in the kv table
// into the secret store.
func (db *DB) migrateSecrets() {
	for k := range secretKeys {
		var v string
		if db.QueryRow(`SELECT value FROM kv WHERE key=?`, k).Scan(&v) != nil {
			continue
		}
		if v != "" {
			if err := secretSet(k, v); err != nil {
				log.Printf("secrets: could not move %s: %v", k, err)
				continue
			}
		}
		db.Exec(`DELETE FROM kv WHERE key=?`, k)
	}
}
