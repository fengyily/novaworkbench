package llm

import (
	"fmt"
	"regexp"
	"strings"
)

// Attachment markers across the LLM round-trip.
//
// The editor inserts a placeholder for every pasted screenshot:
// `![image](nova://attachment/<att_id>)` (see
// frontend/src/components/RichDescriptionEditor). The organizer's job is to
// restructure prose into a Markdown template, and a model asked to do that
// will happily drop an inline reference it does not understand — and a
// dropped screenshot is worse than an imperfect document, because the user
// pasted it precisely because the text does not carry that information.
//
// So the markers are swapped for short numbered sentinels before the request
// and restored afterwards:
//
//	protect: `![image](nova://attachment/att_1)` → `[[ATTACH_1]]`
//	restore: `[[ATTACH_1]]` → `![image](nova://attachment/att_1)`
//
// A sentinel the model dropped is re-appended at the end of the document: the
// image must survive the trip even when the model ignores the instruction to
// keep it.

var (
	// attachImageRe matches the whole Markdown image form.
	attachImageRe = regexp.MustCompile(`!\[[^\]]*\]\(\s*nova://attachment/[A-Za-z0-9_-]+\s*\)`)
	// attachBareRe matches a marker that is not wrapped in an image tag
	// (someone pasted the raw placeholder into prose).
	attachBareRe = regexp.MustCompile(`nova://attachment/[A-Za-z0-9_-]+`)
	// attachSentinelRe matches a sentinel that survived into the output
	// without a matching marker — the model renumbered them, or invented one.
	attachSentinelRe = regexp.MustCompile(`\[\[ATTACH_\d+\]\]`)
)

// protectAttachmentMarkers replaces every attachment marker in text with a
// numbered sentinel. It returns the protected text and the markers it minted,
// in the order they appeared.
func protectAttachmentMarkers(text string) (string, []string) {
	if !strings.Contains(text, "nova://attachment/") {
		return text, nil
	}
	var markers []string
	replace := func(marker string) string {
		markers = append(markers, marker)
		return fmt.Sprintf("[[ATTACH_%d]]", len(markers))
	}
	protected := attachImageRe.ReplaceAllStringFunc(text, replace)
	protected = attachBareRe.ReplaceAllStringFunc(protected, replace)
	return protected, markers
}

// restoreAttachmentMarkers puts the original markers back into the organized
// Markdown. A sentinel the model kept is substituted in place; one it dropped
// is appended at the end so the image is not silently lost. Any sentinel left
// over (the model renumbered or invented one) is stripped — a raw
// `[[ATTACH_7]]` in a user-facing document is worse than a missing picture.
func restoreAttachmentMarkers(markdown string, markers []string) string {
	if len(markers) == 0 {
		return markdown
	}
	var missing []string
	for i, marker := range markers {
		sentinel := fmt.Sprintf("[[ATTACH_%d]]", i+1)
		if strings.Contains(markdown, sentinel) {
			markdown = strings.ReplaceAll(markdown, sentinel, marker)
			continue
		}
		missing = append(missing, marker)
	}
	// Strip leftovers before appending, so a renumbered sentinel cannot be
	// mistaken for a real reference.
	markdown = attachSentinelRe.ReplaceAllString(markdown, "")
	if len(missing) == 0 {
		return markdown
	}
	return strings.TrimRight(markdown, "\n") + "\n\n" + strings.Join(missing, "\n\n") + "\n"
}
