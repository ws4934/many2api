package mediafile

import (
	"encoding/binary"
	"io"
	"math"
)

// VideoDuration reads container duration metadata without decoding video.
// Unknown, truncated and non-finite durations are rejected, not treated as zero.
func VideoDuration(data []byte) (float64, bool) {
	return durationOf(span{data: data, size: len(data)}, VideoType(data))
}

// VideoDurationAt reads the headers of an already staged video. The MIME type
// and length come from staging. No seek or full read of the payload is needed.
func VideoDurationAt(r io.ReaderAt, size int64, mime string) (float64, bool) {
	if size <= 0 || size > int64(math.MaxInt) {
		return 0, false
	}
	return durationOf(span{file: &headerReader{r: r}, size: int(size)}, mime)
}

// VideoCompleteAt checks the outer container, not the codec. A partial
// transfer may include a perfectly valid ftyp header but no media or index.
// Read only bounded box headers, never the compressed samples.
func VideoCompleteAt(r io.ReaderAt, size int64, mime string) bool {
	if size <= 0 || size > int64(math.MaxInt) {
		return false
	}
	data := span{file: &headerReader{r: r}, size: int(size)}
	switch mime {
	case "video/mp4", "video/quicktime":
		return mp4Box(data, "moov").size > 0 && mp4Box(data, "mdat").size > 0
	case "video/webm":
		segment := ebmlChild(data, 0x18538067)
		return ebmlChild(segment, 0x1654ae6b).size > 0 && ebmlChild(segment, 0x1f43b675).size > 0
	}
	return false
}

// A span is a bounded box inside a byte slice or file. File spans share a
// scratch buffer; callers consume each header before requesting the next.
type span struct {
	data         []byte
	file         *headerReader
	offset, size int
}
type headerReader struct {
	r     io.ReaderAt
	buf   [32]byte
	reads int
}

func (s span) head(n int) []byte {
	n = min(n, s.size)
	if s.file == nil {
		return s.data[s.offset : s.offset+n]
	}
	f := s.file
	// Pathological files with thousands of tiny boxes must not cause
	// unbounded random I/O just to obtain optional metadata.
	if f.reads >= 4096 {
		return nil
	}
	f.reads++
	if nread, _ := f.r.ReadAt(f.buf[:n], int64(s.offset)); nread != n {
		return nil
	}
	return f.buf[:n]
}

func (s span) sub(start, end int) span {
	s.offset += start
	s.size = end - start
	return s
}

func durationOf(data span, mime string) (float64, bool) {
	var seconds float64
	switch mime {
	case "video/mp4", "video/quicktime":
		seconds = mp4Duration(data)
	case "video/webm":
		seconds = webmDuration(data)
	}
	return seconds, seconds > 0 && !math.IsNaN(seconds) && !math.IsInf(seconds, 0)
}

func mp4Box(data span, want string) span {
	for data.size >= 8 {
		b := data.head(16)
		if len(b) < 8 {
			return span{}
		}
		size, header := uint64(binary.BigEndian.Uint32(b)), 8
		switch size {
		case 0:
			size = uint64(data.size)
		case 1:
			if len(b) < 16 {
				return span{}
			}
			size, header = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < uint64(header) || size > uint64(data.size) {
			return span{}
		}
		if string(b[4:8]) == want {
			return data.sub(header, int(size))
		}
		data = data.sub(int(size), data.size)
	}
	return span{}
}

func mp4Duration(data span) float64 {
	mvhd := mp4Box(mp4Box(data, "moov"), "mvhd").head(32)
	if len(mvhd) < 20 {
		return 0
	}
	var scale uint32
	var duration uint64
	switch mvhd[0] {
	case 0:
		scale, duration = binary.BigEndian.Uint32(mvhd[12:]), uint64(binary.BigEndian.Uint32(mvhd[16:]))
		if duration == math.MaxUint32 {
			return 0 // ISO BMFF unknown duration
		}
	case 1:
		if len(mvhd) < 32 {
			return 0
		}
		scale, duration = binary.BigEndian.Uint32(mvhd[20:]), binary.BigEndian.Uint64(mvhd[24:])
		if duration == math.MaxUint64 {
			return 0
		}
	default:
		return 0
	}
	if scale == 0 {
		return 0
	}
	return float64(duration) / float64(scale)
}

// ebmlInt returns an ID (marker retained) or size (marker removed). All-one
// sizes are marked unknown; only the outer Segment may use an unknown size.
func ebmlInt(data []byte, id bool) (value uint64, width int, unknown bool) {
	if len(data) == 0 || data[0] == 0 {
		return 0, 0, false
	}
	width = 1
	for data[0]&(0x80>>uint(width-1)) == 0 {
		width++
	}
	if width > len(data) || (id && width > 4) {
		return 0, 0, false
	}
	for _, b := range data[:width] {
		value = value<<8 | uint64(b)
	}
	if !id {
		mask := uint64(1)<<(7*width) - 1
		value &= mask
		unknown = value == mask
	}
	return
}

func ebmlElement(data span) (tag uint64, body, rest span, ok bool) {
	b := data.head(12)
	tag, n, _ := ebmlInt(b, true)
	if n == 0 {
		return 0, span{}, span{}, false
	}
	size, m, unknown := ebmlInt(b[n:], false)
	if m == 0 {
		return 0, span{}, span{}, false
	}
	header := n + m
	if unknown {
		if tag != 0x18538067 && tag != 0x1f43b675 {
			return 0, span{}, span{}, false
		}
		size = uint64(data.size - header)
	}
	if size > uint64(data.size-header) {
		return 0, span{}, span{}, false
	}
	end := header + int(size)
	return tag, data.sub(header, end), data.sub(end, data.size), true
}

func ebmlChild(data span, want uint64) span {
	for data.size > 0 {
		tag, body, rest, ok := ebmlElement(data)
		if !ok {
			return span{}
		}
		if tag == want {
			return body
		}
		data = rest
	}
	return span{}
}

func webmDuration(data span) float64 {
	info := ebmlChild(ebmlChild(data, 0x18538067), 0x1549a966)
	scale, duration := uint64(1000000), float64(0)
	for info.size > 0 {
		tag, element, rest, ok := ebmlElement(info)
		if !ok {
			return 0
		}
		info = rest
		if tag != 0x2ad7b1 && tag != 0x4489 {
			continue
		}
		if element.size == 0 || element.size > 8 {
			return 0
		}
		body := element.head(8)
		if len(body) != element.size {
			return 0
		}
		switch tag {
		case 0x2ad7b1: // TimestampScale, nanoseconds
			scale = 0
			for _, b := range body {
				scale = scale<<8 | uint64(b)
			}
		case 0x4489: // Duration, in TimestampScale units
			switch len(body) {
			case 4:
				duration = float64(math.Float32frombits(binary.BigEndian.Uint32(body)))
			case 8:
				duration = math.Float64frombits(binary.BigEndian.Uint64(body))
			default:
				return 0
			}
		}
	}
	return duration * float64(scale) / 1e9
}
