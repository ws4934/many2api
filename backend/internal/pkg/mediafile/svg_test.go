package mediafile

import "testing"

func TestStaticSVG(t *testing.T) {
	const doc = `<svg xmlns="http://www.w3.org/2000/svg" width="80" height="90">`
	for _, s := range []string{`<script/>`, `<image href="data:image/png;base64,AAA"/>`, `<use href="#b"/>`, `<foreignObject/>`, `<path style="fill:red"/>`, `<path fill="url(https://example.org)"/>`, `<a/>`, `<animate/>`, `<rect onclick="a"/>`, `<g xmlns="urn:bad"/>`, `</svg>` + doc, `<text>&bad;</text>`, `<path>`, `<?xml-stylesheet href="test"?>`} {
		if _, _, ok := StaticSVG([]byte(doc + s + "</svg>")); ok {
			t.Errorf("unsafe: %s", s)
		}
	}
	if w, h, ok := StaticSVG([]byte(doc + `<text x="1">Hello &amp; world</text></svg>`)); !ok || w != 80 || h != 90 {
		t.Fatal("bad dimensions")
	}
}

func TestStaticSVGDimensions(t *testing.T) {
	doc := func(attrs string) []byte {
		return []byte(`<svg xmlns="http://www.w3.org/2000/svg" ` + attrs + `></svg>`)
	}
	for _, attrs := range []string{`width="10" width="60" height="120"`, `width="100%" height="100%"`, `viewBox="0 0 300px 200"`, `width="NaN%" viewBox="0 0 300 200"`, `width="100%" height="100%" viewBox="0 0 8000 8000"`, `viewBox="0 0 20 20"><path d="" d=""/>`} {
		if _, _, ok := StaticSVG(doc(attrs)); ok {
			t.Error(attrs)
		}
	}
	if w, h, ok := StaticSVG(doc(`width="100%" height="100%" viewBox="0 0 300 200"`)); !ok || w != 300 || h != 200 {
		t.Fatal(w, h, ok)
	}
}
