package detect

import (
	"bytes"
	"regexp"

	"github.com/Vasant18/rewind/store"
)

// Patterns for keys an agent should not be writing into files. Each is
// specific enough to mean a real key, not a word that looks like one.
var secretPatterns = map[string]*regexp.Regexp{
	"AWS access key":  regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	"GitHub token":    regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`),
	"private key":     regexp.MustCompile(`-----BEGIN (?:[A-Z]+ )?PRIVATE KEY-----`),
	"Anthropic key":   regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`),
	"OpenAI key":      regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9]{32,}`),
	"Slack token":     regexp.MustCompile(`\bxox[abpr]-[A-Za-z0-9-]{10,}`),
	"Google API key":  regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	"Stripe live key": regexp.MustCompile(`\b[rs]k_live_[0-9A-Za-z]{20,}`),
}

// secretSample bounds how much of each changed file is searched.
const secretSample = 1 << 20

// secrets finds keys in added or rewritten files that the file did not hold
// before, so a config that always had one does not alarm on every edit.
func (d *Detector) secrets(cs []store.Change) ([]store.Alarm, error) {
	var hits []string
	kinds := map[string]bool{}
	for _, c := range cs {
		if c.New.Kind != store.File || c.Op == store.Deleted {
			continue
		}
		b, err := head(d.st, c.New.Chunks, secretSample)
		if err != nil {
			return nil, err
		}
		var old []byte
		if c.Op == store.Modified && c.Old.Kind == store.File {
			if old, err = head(d.st, c.Old.Chunks, secretSample); err != nil {
				return nil, err
			}
		}
		for name, re := range secretPatterns {
			for _, m := range re.FindAll(b, 8) {
				if !bytes.Contains(old, m) {
					hits = append(hits, c.Path)
					kinds[name] = true
					break
				}
			}
		}
	}
	if len(hits) == 0 {
		return nil, nil
	}
	detail := "a key was written into a file: "
	for i, k := range dedupe(mapKeys(kinds)) {
		if i > 0 {
			detail += ", "
		}
		detail += k
	}
	return []store.Alarm{{Rule: "secret", Act: d.cfg.SecretAct, Detail: detail, Paths: trim(dedupe(hits))}}, nil
}

func mapKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
