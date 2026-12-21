package core

import (
	"errors"
	"fmt"
	"strings"
)

// UserError is an error the UI can show in the user's language: it carries a stable
// code plus arguments, and an optional raw detail (usually the text of an upstream error).
type UserError struct {
	Code   string         `json:"code"`
	Args   map[string]any `json:"args,omitempty"`
	Detail string         `json:"detail,omitempty"`
}

// English fallbacks, used for logs and for any client that does not know a code.
var userErrorText = map[string]string{
	"bad_request":             "bad request",
	"empty_line":              "empty line",
	"empty_query":             "empty search query",
	"no_files_selected":       "no files selected",
	"no_release_id":           "no release id",
	"bad_url":                 "bad link",
	"unavailable":             "not available",
	"discogs_not_connected":   "connect Discogs in Settings first",
	"discogs_token_rejected":  "Discogs rejected the token",
	"cosine_not_connected":    "add a cosine.club API key in Settings first",
	"cosine_key_rejected":     "cosine.club rejected the key",
	"slskd_not_configured":    "set up Soulseek in Settings",
	"slsk_no_login":           "enter your Soulseek login in Settings",
	"slskd_builtin_starting":  "Soulseek is starting, try again in a moment",
	"slskd_install_failed":    "could not download slskd",
	"slskd_start_failed":      "could not start slskd",
	"slskd_exited":            "slskd stopped unexpectedly",
	"slskd_unsupported":       "the built-in Soulseek client is not available for this system",
	"share_bad_path":          "choose a folder",
	"share_not_folder":        "not a folder",
	"share_exists":            "this folder is already shared",
	"share_remote_config_off": "the server's slskd does not allow changing its settings (remote_configuration is off)",
	"share_save_failed":       "slskd did not accept the new settings",
	"bad_port":                "the port must be a number from 1024 to 65535",
	"no_folder_picker":        "the folder picker is not available",
	"slskd_rejected":          "slskd is unreachable or rejected the key",
	"master_release_link":     "a link to a specific release is needed, not a master",
	"bad_release_link":        "could not read the release link or id",
	"nothing_to_play":         "nothing playable found",
	"bc_window_unavailable":   "the Bandcamp window is not available",
	"bc_timeout":              "Bandcamp did not answer in time",
	"bc_window_closed":        "the Bandcamp window was closed before the sync finished",
	"xfer_not_configured":     "file transfer is off",
	"xfer_not_found":          "file not found in the slskd downloads folder",
	"xfer_size_mismatch":      "copied file size does not match",
	"xfer_remote_failed":      "the download failed on slskd",
	"sftp_hostkey_changed":    "the SFTP server key changed",
	"sftp_no_agent":           "no SSH agent found",
	"secret_store":            "could not access Windows Credential Manager",
}

func (e *UserError) Error() string {
	msg, ok := userErrorText[e.Code]
	if !ok {
		msg = e.Code
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// uerr builds a UserError. kv are key/value pairs for Args; a trailing error becomes Detail.
func uerr(code string, kv ...any) *UserError {
	e := &UserError{Code: code}
	if n := len(kv); n%2 == 1 {
		switch last := kv[n-1].(type) {
		case error:
			e.Detail = last.Error()
		case string:
			e.Detail = last
		default:
			e.Detail = fmt.Sprint(last)
		}
		kv = kv[:n-1]
	}
	for i := 0; i+1 < len(kv); i += 2 {
		if e.Args == nil {
			e.Args = map[string]any{}
		}
		e.Args[fmt.Sprint(kv[i])] = kv[i+1]
	}
	return e
}

func asUserError(err error) (*UserError, bool) {
	var ue *UserError
	ok := errors.As(err, &ue)
	return ue, ok
}

// joinErrs joins several partial failures into one detail string.
func joinErrs(errs []string) string { return strings.Join(errs, "; ") }
