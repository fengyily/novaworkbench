package llm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestProtectAttachmentMarkers pins the sentinel swap: the organizer's
// round-trip must not see the raw marker (a model asked to restructure prose
// into a template will drop an inline reference it does not understand, and
// a dropped screenshot is worse than an imperfect document).
func TestProtectAttachmentMarkers(t *testing.T) {
	cases := []struct {
		name       string
		in         string
		wantText   string
		wantMarker []string
	}{
		{
			name:       "image form",
			in:         "看图\n\n![image](nova://attachment/att_a1b2)\n",
			wantText:   "看图\n\n[[ATTACH_1]]\n",
			wantMarker: []string{"![image](nova://attachment/att_a1b2)"},
		},
		{
			name:       "two images",
			in:         "![image](nova://attachment/att_1)\n\n![image](nova://attachment/att_2)",
			wantText:   "[[ATTACH_1]]\n\n[[ATTACH_2]]",
			wantMarker: []string{"![image](nova://attachment/att_1)", "![image](nova://attachment/att_2)"},
		},
		{
			name:       "bare marker",
			in:         "见 nova://attachment/att_x 里的内容",
			wantText:   "见 [[ATTACH_1]] 里的内容",
			wantMarker: []string{"nova://attachment/att_x"},
		},
		{
			name:       "no marker",
			in:         "普通描述",
			wantText:   "普通描述",
			wantMarker: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, markers := protectAttachmentMarkers(tc.in)
			if got != tc.wantText {
				t.Errorf("protected = %q, want %q", got, tc.wantText)
			}
			if len(markers) != len(tc.wantMarker) {
				t.Fatalf("markers = %v, want %v", markers, tc.wantMarker)
			}
			for i, want := range tc.wantMarker {
				if markers[i] != want {
					t.Errorf("marker[%d] = %q, want %q", i, markers[i], want)
				}
			}
		})
	}
}

// TestRestoreAttachmentMarkers pins the three restore outcomes: kept in place,
// dropped by the model (re-appended so the image is not lost), and a
// leftover sentinel (stripped — a raw [[ATTACH_7]] in a user-facing document
// is worse than a missing picture).
func TestRestoreAttachmentMarkers(t *testing.T) {
	marker := "![image](nova://attachment/att_a1b2)"

	t.Run("kept in place", func(t *testing.T) {
		got := restoreAttachmentMarkers("## 背景\n\n[[ATTACH_1]]\n\n## 目标", []string{marker})
		if !strings.Contains(got, "## 背景\n\n"+marker) {
			t.Errorf("restored = %q, want the marker back in place", got)
		}
		if strings.Contains(got, "ATTACH_1") {
			t.Errorf("restored = %q, want no sentinel left", got)
		}
	})

	t.Run("dropped by the model is re-appended", func(t *testing.T) {
		got := restoreAttachmentMarkers("## 背景\n\n只有文字", []string{marker})
		if !strings.Contains(got, marker) {
			t.Errorf("restored = %q, want the dropped image re-appended", got)
		}
		if !strings.Contains(got, "## 背景") {
			t.Errorf("restored = %q, want the organized text kept", got)
		}
	})

	t.Run("leftover sentinel is stripped", func(t *testing.T) {
		got := restoreAttachmentMarkers("## 背景\n\n[[ATTACH_9]]", []string{marker})
		if strings.Contains(got, "ATTACH_9") {
			t.Errorf("restored = %q, want the stray sentinel removed", got)
		}
	})

	t.Run("no markers is a no-op", func(t *testing.T) {
		got := restoreAttachmentMarkers("## 背景", nil)
		if got != "## 背景" {
			t.Errorf("restored = %q, want it unchanged", got)
		}
	})
}

// TestFormatAndTitleKeepsAttachmentMarkers is the end-to-end guard: the
// organizer's upstream answer comes back WITHOUT the image (the model
// dropped it), and the stored Markdown must still carry it.
func TestFormatAndTitleKeepsAttachmentMarkers(t *testing.T) {
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		seen = string(body)
		w.Header().Set("Content-Type", "application/json")
		// A model that dropped the image and renumbered the sentinel.
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` +
			`"{\"title\":\"标题\",\"markdown\":\"## 需求背景\\n只有文字\"}"` +
			`}}]}`))
	}))
	defer srv.Close()

	markdown, title, _, err := formatAndTitleViaHTTP(srv.URL, "k", "m",
		"原始描述\n\n![image](nova://attachment/att_a1b2)", "requirement")
	if err != nil {
		t.Fatalf("formatAndTitleViaHTTP: %v", err)
	}
	if title != "标题" {
		t.Errorf("title = %q, want %q", title, "标题")
	}
	if !strings.Contains(markdown, "![image](nova://attachment/att_a1b2)") {
		t.Errorf("markdown = %q, want the pasted image preserved", markdown)
	}
	if strings.Contains(seen, "nova://attachment/") {
		t.Errorf("upstream request = %q, want the raw marker replaced by a sentinel", seen)
	}
	if !strings.Contains(seen, "ATTACH_1") {
		t.Errorf("upstream request = %q, want it to carry the sentinel", seen)
	}
}
