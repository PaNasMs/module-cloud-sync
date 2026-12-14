package syncer

import (
	"context"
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
