package rag

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Verification is the result of checking an answer against the passages it cites.
type Verification struct {
	Passed bool `json:"passed"`
	// Reason says what failed: "no citation", "cites a source that was not given",
	// "number not in the cited sources". Empty when Passed.
	Reason string `json:"reason,omitempty"`
	// UnsupportedNumbers lists numbers in the answer that no cited source contains.
	UnsupportedNumbers []string `json:"unsupported_numbers,omitempty"`
}

const defaultVerifyFallback = "I could not find a verified answer to this in the documents."

// VerifyAnswer checks an answer that cites its sources as [1], [2]...:
//   - it must cite at least one source;
//   - every cited number must be one of the sources it was given (1..len(sources));
//   - every number in the answer (a price, a quantity, a date) must also appear in
//     the cited sources. The model may not invent figures.
//
// sources[i] is the text of source [i+1]. It is code, not a model, that decides.
func VerifyAnswer(answer string, sources []string) Verification {
	cited := map[int]bool{}
	for _, m := range citeRE.FindAllStringSubmatch(answer, -1) {
		n, _ := strconv.Atoi(m[1])
		cited[n] = true
	}
	if len(cited) == 0 {
		return Verification{Reason: "no citation"}
	}
	var text strings.Builder
	for n := range cited {
		if n < 1 || n > len(sources) {
			return Verification{Reason: fmt.Sprintf("cites a source that was not given: [%d]", n)}
		}
		text.WriteString(sources[n-1])
		text.WriteByte('\n')
	}
	// The [n] markers themselves are not facts.
	bad := UnsupportedNumbers(citeRE.ReplaceAllString(answer, ""), text.String())
	if len(bad) > 0 {
		return Verification{Reason: "number not in the cited sources", UnsupportedNumbers: bad}
	}
	return Verification{Passed: true}
}

var numberRE = regexp.MustCompile(`\d+(?:[.,:]\d+)*`)

// normNumber makes "1,500", "1 500" style variants comparable: it drops thousands
// separators (a comma or dot followed by exactly three digits at the end), and
// keeps a decimal point or a time colon.
func normNumber(s string) string {
	s = strings.TrimRight(s, ".,:")
	for _, sep := range []string{",", "."} {
		parts := strings.Split(s, sep)
		if len(parts) > 1 {
			ok := true
			for _, p := range parts[1:] {
				if len(p) != 3 {
					ok = false
				}
			}
			if ok {
				s = strings.Join(parts, "")
			}
		}
	}
	return s
}

// UnsupportedNumbers returns the numbers in answer that do not appear in source.
// Numbers are whole tokens: 15 is not found inside 150, and 1,500 equals 1500.
func UnsupportedNumbers(answer, source string) []string {
	have := map[string]bool{}
	for _, n := range numberRE.FindAllString(source, -1) {
		have[normNumber(n)] = true
		have[strings.TrimRight(n, ".,:")] = true
	}
	var bad []string
	seen := map[string]bool{}
	for _, n := range numberRE.FindAllString(answer, -1) {
		k := normNumber(n)
		if !have[k] && !have[strings.TrimRight(n, ".,:")] && !seen[k] {
			seen[k] = true
			bad = append(bad, n)
		}
	}
	return bad
}

// NumbersGrounded is true when every number in answer also appears in source.
func NumbersGrounded(answer, source string) bool { return len(UnsupportedNumbers(answer, source)) == 0 }
