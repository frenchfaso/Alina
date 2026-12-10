package alina

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Evidence belongs to one worker. Only results actually present in its active
// history can be folded. Originals are stored outside its writable workspace.
func workerEvidenceSpec() ToolSpec {
	str := map[string]any{"type": "string"}
	return ToolSpec{Name: "evidence", Description: "Shorten a bulky tool result in your working context when useful. Supply its evidence ref and a brief summary with source references. To reread the saved original, supply only ref and optional byte offset (pages of 8 KiB).", Parameters: map[string]any{"type": "object", "properties": map[string]any{"ref": str, "summary": str, "offset": map[string]any{"type": "integer", "minimum": 0}}, "required": []string{"ref"}}}
}

func evidenceHeader(ref string) string { return "[evidence " + ref + "]\n" }

func (e *Engine) workerEvidencePath(j *runningJob, ref string) string {
	return filepath.Join(e.Dir, "delegates", j.ID, "evidence", ref)
}

func (e *Engine) workerEvidence(j *runningJob, history []Message, raw string) (string, error) {
	var a struct {
		Ref     string
		Summary *string
		Offset  int
	}
	if j.Kind != "delegate" || len(raw) > 10000 || json.Unmarshal([]byte(raw), &a) != nil || len(a.Ref) != 24 || a.Offset < 0 {
		return "", errors.New("invalid worker evidence request")
	}
	if _, err := hex.DecodeString(a.Ref); err != nil {
		return "", errors.New("invalid evidence ref")
	}
	path := e.workerEvidencePath(j, a.Ref)
	if a.Summary == nil {
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return "", errors.New("no saved result for this ref")
		}
		if err != nil {
			return "", err
		}
		if a.Offset > len(b) || (a.Offset < len(b) && !utf8.RuneStart(b[a.Offset])) {
			return "", errors.New("invalid evidence offset")
		}
		end := min(len(b), a.Offset+8192)
		for end < len(b) && !utf8.RuneStart(b[end]) {
			end--
		}
		e.Events.emit("worker.evidence_read", nil, "job_id", j.ID, "ref", a.Ref)
		return jsonText(map[string]any{"text": string(b[a.Offset:end]), "next_offset": end, "complete": end == len(b)}), nil
	}
	note := strings.TrimSpace(*a.Summary)
	if len(note) == 0 || len(note) > 1200 || a.Offset != 0 {
		return "", errors.New("supply a summary of 1-1200 bytes")
	}
	header := evidenceHeader(a.Ref)
	folded := "[Folded evidence " + a.Ref + "; reopen with evidence]\n" + note
	for i := range history {
		m := &history[i]
		if m.Role != "tool" || m.ArchiveID != a.Ref || !strings.HasPrefix(m.Content, header) {
			continue
		}
		original := strings.TrimPrefix(m.Content, header)
		if len(folded) >= len(original) {
			return "", errors.New("summary must shorten the result")
		}
		m.Content = folded
		for k := i; k < len(history); k++ {
			history[k].Context = nil
		}
		saved := len(original) - len(folded)
		e.Events.emit("worker.evidence_folded", nil, "job_id", j.ID, "ref", a.Ref, "saved_bytes", saved)
		return fmt.Sprintf("Folded %s; saved %d bytes.", a.Ref, saved), nil
	}
	return "", errors.New("ref is not an unfolded result in the current context")
}
