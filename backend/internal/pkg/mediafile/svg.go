package mediafile

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const MaxSVGBytes = 512 << 10
const SVGType = "image/svg+xml"

var ErrInvalidSVG = errors.New("无效的静态 SVG")

var svgPaint = regexp.MustCompile(`^(?:[a-zA-Z]+|#[a-fA-F0-9]{3,8}|(?:rgb|hsl)a?\([0-9.,% /+-]+\)|url\(#[a-zA-Z_][a-zA-Z0-9_.-]*\))$`)

// StaticSVG accepts only a bounded, passive drawing vocabulary. Never accept
// arbitrary XML, links, CSS, event handlers, animation, external resources or
// reusable subtrees. The same check protects both inline and archived output.
func StaticSVG(data []byte) (width, height int, valid bool) {
	if len(data) == 0 || len(data) > MaxSVGBytes {
		return 0, 0, false
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	const ns = "http://www.w3.org/2000/svg"
	depth, nodes := 0, 0
	seen := make(map[string]struct{})
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return width, height, depth == 0 && width > 0 && height > 0
		}
		if err != nil {
			return 0, 0, false
		}
		switch v := token.(type) {
		case xml.StartElement:
			if v.Name.Space != ns || depth >= 32 || nodes >= 4096 || len(v.Attr) > 64 {
				return 0, 0, false
			}
			if depth == 0 {
				if nodes != 0 || v.Name.Local != "svg" {
					return 0, 0, false
				}
				width, height = svgSize(v.Attr)
			} else {
				switch v.Name.Local {
				case "g", "defs", "title", "desc", "path", "rect", "circle", "ellipse", "line", "polyline", "polygon", "text", "tspan", "linearGradient", "radialGradient", "stop":
				default:
					return 0, 0, false
				}
			}
			nodes++
			depth++
			clear(seen)
			for _, a := range v.Attr {
				if _, duplicate := seen[a.Name.Local]; duplicate || a.Name.Space != "" {
					return 0, 0, false
				}
				seen[a.Name.Local] = struct{}{}
				switch a.Name.Local {
				case "xmlns":
					if depth != 1 || a.Value != ns {
						return 0, 0, false
					}
				case "fill", "stroke", "stop-color", "color":
					if !svgPaint.MatchString(strings.TrimSpace(a.Value)) {
						return 0, 0, false
					}
				case "width", "height", "viewBox", "version", "preserveAspectRatio", "id", "x", "y", "x1", "x2", "y1", "y2", "cx", "cy", "r", "rx", "ry", "fx", "fy", "d", "points", "transform", "fill-rule", "fill-opacity", "stroke-width", "stroke-opacity", "stroke-linecap", "stroke-linejoin", "stroke-miterlimit", "stroke-dasharray", "stroke-dashoffset", "opacity", "font-family", "font-size", "font-weight", "font-style", "text-anchor", "dominant-baseline", "dx", "dy", "letter-spacing", "gradientUnits", "gradientTransform", "offset", "stop-opacity":
				default:
					return 0, 0, false
				}
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(v)) != 0 {
				return 0, 0, false
			}
		case xml.Comment:
		default:
			return 0, 0, false
		}
	}
}

func svgSize(attrs []xml.Attr) (int, int) {
	var w, h, vw, vh int
	side := func(s string) int {
		val, err := strconv.ParseFloat(s, 64)
		if err != nil || !(val >= 1 && val <= 8192) {
			return 0
		}
		return int(math.Round(val))
	}
	for _, a := range attrs {
		switch a.Name.Local {
		case "width", "height":
			value := strings.TrimSpace(a.Value)
			if pct, ok := strings.CutSuffix(value, "%"); ok {
				// Relative dimensions have no intrinsic pixel size. The
				// viewBox below must supply the dimensions instead.
				n, err := strconv.ParseFloat(pct, 64)
				if err != nil || !(n > 0 && n <= 100) {
					return 0, 0
				}
				continue
			}
			dim := side(strings.TrimSuffix(value, "px"))
			if dim == 0 {
				return 0, 0
			}
			if a.Name.Local == "width" {
				w = dim
			} else {
				h = dim
			}
		case "viewBox":
			values := strings.Fields(strings.ReplaceAll(a.Value, ",", " "))
			if len(values) != 4 {
				return 0, 0
			}
			for _, s := range values[:2] {
				v, err := strconv.ParseFloat(s, 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					return 0, 0
				}
			}
			vw, vh = side(values[2]), side(values[3])
			if vw == 0 || vh == 0 {
				return 0, 0
			}
		}
	}
	if w == 0 && h == 0 {
		w, h = vw, vh
	}
	if w*h > 25_000_000 {
		return 0, 0
	}
	return w, h
}
