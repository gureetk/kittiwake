package mailsync

import (
	"strings"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/store"
)

// specialUseRoles maps special-use attributes (RFC 6154) to JMAP roles.
var specialUseRoles = map[string]string{
	`\all`:       "all",
	`\archive`:   "archive",
	`\drafts`:    "drafts",
	`\flagged`:   "flagged",
	`\important`: "important",
	`\junk`:      "junk",
	`\sent`:      "sent",
	`\trash`:     "trash",
}

// nameRoles are the names servers without special-use attributes commonly
// give their folders, by role.
var nameRoles = map[string]string{
	"archive": "archive", "archives": "archive",
	"drafts": "drafts", "draft": "drafts",
	"junk": "junk", "spam": "junk", "junk e-mail": "junk", "junk email": "junk", "bulk mail": "junk",
	"sent": "sent", "sent items": "sent", "sent messages": "sent", "sent mail": "sent",
	"trash": "trash", "deleted items": "trash", "deleted messages": "trash", "bin": "trash",
}

// folderInfos describes the server's folders for the index, giving each
// its JMAP role.
//
// JMAP allows a role on one mailbox only. A role from a special-use
// attribute comes first; otherwise the role goes to a folder with a usual
// name for it, at the top of the hierarchy or directly under the inbox, as
// on servers that keep every folder there.
func folderInfos(folders []imapread.Folder) []store.FolderInfo {
	infos := make([]store.FolderInfo, len(folders))
	taken := map[string]bool{}
	for i, f := range folders {
		infos[i] = store.FolderInfo{Name: f.Name, Delimiter: f.Delimiter, Subscribed: f.Subscribed, Selectable: f.Selectable}
		if f.Name == "INBOX" && !taken["inbox"] {
			infos[i].Role, taken["inbox"] = "inbox", true
		}
	}
	for i, f := range folders {
		if infos[i].Role != "" {
			continue
		}
		if role := specialUseRoles[strings.ToLower(f.SpecialUse)]; role != "" && !taken[role] {
			infos[i].Role, taken[role] = role, true
		}
	}
	for i, f := range folders {
		if infos[i].Role != "" || !f.Selectable {
			continue
		}
		name := f.Name
		if f.Delimiter != "" {
			parts := strings.Split(name, f.Delimiter)
			switch {
			case len(parts) == 1:
			case len(parts) == 2 && strings.EqualFold(parts[0], "INBOX"):
				name = parts[1]
			default:
				continue
			}
		}
		if role := nameRoles[strings.ToLower(name)]; role != "" && !taken[role] {
			infos[i].Role, taken[role] = role, true
		}
	}
	return infos
}
