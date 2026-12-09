package mailbox

import (
	"mime"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

const (
	maxUploadAttachments = 10
	maxUploadBytes       = 12 << 20
	maxDownloadBytes     = 25 << 20
	maxFileNameBytes     = 255
	maxSendJSONBytes     = maxMessageJSONBytes + (maxUploadBytes/3)*4 + maxUploadAttachments*2048
)

type mailAttachment struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	ContentType string  `json:"contentType"`
	Size        *uint32 `json:"size,omitempty"`
}

type attachmentPart struct {
	mailAttachment
	part *imap.BodyStructure
	path []int
}

func tooLarge() error { return platform.NewError(413, "client.mail.attachmentTooLarge") }

func attachmentName(value string) string {
	name := path.Base(strings.ReplaceAll(value, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune("<>:\"|?*", r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	reserved := stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" ||
		(len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) &&
			stem[3] >= '1' && stem[3] <= '9')
	if reserved {
		name = "_" + name
	}
	if len(name) > maxFileNameBytes {
		name = strings.ToValidUTF8(name[:maxFileNameBytes], "")
	}
	if name == "" || name == "/" {
		return "attachment"
	}
	return name
}

func attachmentType(value string) string {
	kind, _, err := mime.ParseMediaType(value)
	if err != nil || len(kind) > 127 || strings.Count(kind, "/") != 1 || strings.Contains(kind, "*") {
		return "application/octet-stream"
	}
	return kind
}

func partFilename(part *imap.BodyStructure) string {
	for _, source := range []struct {
		values map[string]string
		key    string
	}{
		{part.DispositionParams, "filename"}, {part.Params, "name"},
	} {
		// Some providers expose raw RFC 2231 continuations in BODYSTRUCTURE.
		_, params, _ := mime.ParseMediaType(mime.FormatMediaType("attachment", source.values))
		if value := params[source.key]; value != "" {
			if strings.Contains(value, "=?") {
				decoder := mime.WordDecoder{CharsetReader: imap.CharsetReader}
				if name, err := decoder.DecodeHeader(value); err == nil {
					return name
				}
			}
			return value
		}
	}
	return ""
}

func partAttachment(part *imap.BodyStructure) (mailAttachment, bool) {
	name := partFilename(part)
	kind := attachmentType(part.MIMEType + "/" + part.MIMESubType)
	named := name != "" || strings.EqualFold(part.Disposition, "attachment")
	file := !strings.HasPrefix(kind, "text/") && !strings.HasPrefix(kind, "multipart/") &&
		part.Id == "" && !strings.EqualFold(part.Disposition, "inline")
	if !named && !file {
		return mailAttachment{}, false
	}
	a := mailAttachment{Name: attachmentName(name), ContentType: kind}
	if strings.HasPrefix(kind, "multipart/") {
		return a, true
	}
	switch strings.ToLower(part.Encoding) {
	case "", "7bit", "8bit", "binary":
		size := part.Size
		a.Size = &size
	default:
		if n, err := strconv.ParseUint(part.DispositionParams["size"], 10, 32); err == nil {
			size := uint32(n)
			a.Size = &size
		}
	}
	return a, true
}

func attachmentParts(root *imap.BodyStructure) []attachmentPart {
	var parts []attachmentPart
	if root == nil {
		return parts
	}
	root.Walk(func(path []int, part *imap.BodyStructure) bool {
		if len(path) == 0 {
			return true
		}
		info, ok := partAttachment(part)
		if !ok {
			return true
		}
		ids := make([]string, len(path))
		for i, n := range path {
			ids[i] = strconv.Itoa(n)
		}
		info.ID = strings.Join(ids, ".")
		parts = append(parts, attachmentPart{info, part, path})
		return false
	})
	return parts
}

func attachmentList(root *imap.BodyStructure) []mailAttachment {
	parts := attachmentParts(root)
	items := make([]mailAttachment, len(parts))
	for i, part := range parts {
		items[i] = part.mailAttachment
	}
	return items
}

func validOutgoingFilename(name string) bool {
	return name != "" && utf8.ValidString(name) && attachmentName(name) == name
}
