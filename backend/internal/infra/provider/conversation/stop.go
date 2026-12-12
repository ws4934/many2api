package conversation

import "strings"

// ApplyStopSequences cuts at the earliest match, breaking ties in request order.
func ApplyStopSequences(text string, sequences []string) (string, string) {
	matchAt := -1
	matched := ""
	for _, sequence := range sequences {
		if sequence == "" {
			continue
		}
		if index := strings.Index(text, sequence); index >= 0 && (matchAt < 0 || index < matchAt) {
			matchAt = index
			matched = sequence
		}
	}
	if matchAt < 0 {
		return text, ""
	}
	return text[:matchAt], matched
}

// StopFilter applies the same rules across streaming chunks. A nil filter
// passes all text through without buffering.
type StopFilter struct {
	sequences []string
	pending   string
	matched   string
}

func NewStopFilter(sequences []string) *StopFilter {
	if len(sequences) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(sequences))
	for _, sequence := range sequences {
		if sequence != "" {
			filtered = append(filtered, sequence)
		}
	}
	return &StopFilter{sequences: filtered}
}

func (f *StopFilter) Push(delta string) (string, string) {
	if f == nil || len(f.sequences) == 0 {
		return delta, ""
	}
	if f.matched != "" {
		return "", f.matched
	}
	text := f.pending + delta
	if emit, matched := ApplyStopSequences(text, f.sequences); matched != "" {
		f.pending = ""
		f.matched = matched
		return emit, matched
	}

	// Hold only the longest suffix that could complete a stop on the next
	// chunk. Skip suffixes that do not start with the sequence's first byte.
	hold := 0
	for _, sequence := range f.sequences {
		tail := text[max(0, len(text)-len(sequence)+1):]
		for len(tail) > hold {
			i := strings.IndexByte(tail[:len(tail)-hold], sequence[0])
			if i < 0 {
				break
			}
			tail = tail[i:]
			if strings.HasPrefix(sequence, tail) {
				hold = len(tail)
				break
			}
			tail = tail[1:]
		}
	}
	f.pending = text[len(text)-hold:]
	return text[:len(text)-hold], ""
}

func (f *StopFilter) Flush() string {
	if f == nil || f.matched != "" {
		return ""
	}
	value := f.pending
	f.pending = ""
	return value
}
