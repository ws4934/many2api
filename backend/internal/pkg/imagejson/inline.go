package imagejson

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
)

// InlineImages uses the existing JSON scanner. Hold at most one encoded
// image, never a complete batch or a second copy of the forwarded body.
// Save must consume the bytes before returning.
type InlineImages struct {
	Save            func([]byte)
	Remaining       int
	buf             []byte
	oversize        bool
	depth           int
	dataKey, inData bool
}

// Only data[].b64_json belongs to the response. Ignore similarly named
// fields in metadata, partial results and nested objects.
func (i *InlineImages) token(c byte, key []byte) {
	switch c {
	case ' ', '\n', '\t', '\r':
		return
	case ':':
		i.dataKey = i.depth == 1 && bytes.Equal(key, []byte(`"data"`))
		return
	case '{', '[':
		if i.depth == 1 {
			i.inData = i.dataKey && c == '['
		}
		i.depth++
	case '}', ']':
		i.depth--
		if i.depth < 2 {
			i.inData = false
		}
	}
	i.dataKey = false
}

func (i *InlineImages) write(chunk []byte) {
	if i.oversize {
		return
	}
	if len(i.buf) == 0 {
		i.buf = append(i.buf, '"')
	}
	if len(i.buf)-1+len(chunk) > base64.StdEncoding.EncodedLen(32<<20) {
		i.oversize = true
		i.buf = nil
		return
	}
	i.buf = append(i.buf, chunk...)
}

func (i *InlineImages) finish() {
	i.Remaining--
	raw := i.buf
	i.buf = nil
	if i.oversize || len(raw) == 0 {
		i.oversize = false
		return
	}
	if bytes.IndexByte(raw, '\\') >= 0 {
		var data []byte
		if json.Unmarshal(append(raw, '"'), &data) == nil && len(data) > 0 {
			i.Save(data)
		}
		return
	}
	raw = raw[1:]
	// Decode in place: every four input bytes produce at most three bytes.
	if n, err := base64.StdEncoding.Decode(raw, raw); err == nil && n > 0 {
		i.Save(raw[:n])
	}
}
