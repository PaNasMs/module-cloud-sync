package syncer

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

const graphRoot = "https://graph.microsoft.com/v1.0/me/drive"
const oneDriveScope = "User.Read Files.ReadWrite"

var driveID = regexp.MustCompile(`^[a-zA-Z0-9!_.-]{1,256}$`)

func oneDriveConfig(identity string) (string, error) {
	kind, id, ok := strings.Cut(identity, ":")
	if !ok || (kind != "personal" && kind != "business") || !driveID.MatchString(id) || id == "." || id == ".." {
		return "", problem("Cloud returned an invalid account identity.")
	}
	return "drive_type = " + kind + "\ndrive_id = " + id + "\n", nil
}

func graphLink(link string) bool {
	u, err := url.Parse(link)
	return err == nil && u.Scheme == "https" && u.Host == "graph.microsoft.com" && u.User == nil && u.Fragment == "" && strings.HasPrefix(u.Path, "/v1.0/") && strings.Contains(u.Path, "/delta")
}

func (e *Engine) oneDriveChanges(ctx context.Context, a Account, cursor string) (string, bool, error) {
	changed := false
	invalid := problem("Cloud returned an invalid change cursor.")
	for range 100 {
		if !graphLink(cursor) {
			return "", false, invalid
		}
		page, err := e.api(ctx, a, cursor, nil)
		if err != nil {
			return "", false, err
		}
		items, ok := page["value"].([]any)
		if !ok {
			return "", false, invalid
		}
		changed = changed || len(items) > 0
		next, end := str(page, "@odata.nextLink"), str(page, "@odata.deltaLink")
		if next == "" {
			if !graphLink(end) {
				return "", false, invalid
			}
			return end, changed, nil
		}
		if end != "" || next == cursor {
			return "", false, invalid
		}
		cursor = next
	}
	return "", false, invalid
}

const invalidVaultHandle = "invalidResourceId: ObjectHandle is Invalid"
const inaccessibleOneDrive = "OneDrive cannot list this location. Choose a folder outside Personal Vault and check for inaccessible shortcuts."

type vaultListingError struct{ name string }

func (e *vaultListingError) Error() string { return inaccessibleOneDrive }
func (e *vaultListingError) Unwrap() error { return problem(inaccessibleOneDrive) }

// rclone 1.60 reports the localized vault shortcut as a directory. Only
// exclude a known root name when Graph rejects its handle on that same line.
var vaultLine = regexp.MustCompile(`(?m)^(?:[0-9/: -]+)?ERROR +: (Personal Vault|Личное хранилище|Особисте сховище|Magazyn osobisty): error listing: [^\r\n]*` + invalidVaultHandle)

func vaultFromLog(log string) string {
	for _, line := range strings.Split(log, "\n") {
		var entry struct{ Level, Object, Msg string }
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &entry) == nil && entry.Level == "error" {
			if entry.Object != "" {
				entry.Msg = entry.Object + ": " + entry.Msg
			}
			if !strings.ContainsAny(entry.Msg, "\r\n") {
				line = "ERROR : " + entry.Msg
			}
		}
		if match := vaultLine.FindStringSubmatch(line); match != nil {
			return match[1]
		}
	}
	return ""
}
func (a Account) vaultFilters() []string {
	if a.vault == "" {
		return nil
	}
	return []string{"--exclude", "/" + a.vault + "/**"}
}
