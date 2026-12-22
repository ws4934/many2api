package register

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSetupDisclosurePage(t *testing.T) {
	const route = `{"pageCategory":"onboarding","pagePath":"/access/disclosure"}`
	const current = `{"disclosureText":"current offer","disclosureVersion":"current_v2"}`
	frame := func(fragment string) string {
		chunk, _ := json.Marshal([]any{1, "0:" + fragment})
		return "<html><script>self.__next_f.push(" + string(chunk) + ")</script></html>"
	}
	for _, tc := range []struct {
		name, document, version string
		redirect                string
	}{
		{"paired", current, "current_v2", ""},
		{"paired JSON alongside RSC", frame(route) + `<script type="application/json">` + current + `</script>`, "current_v2", ""},
		{"terms landing", frame(current), "current_v2", "/access/terms"},
		{"rendered ROW", frame(route), "HATCH_ROW_v0", ""},
		{"Next route with imported error component", frame(route + "\n1c:I[0,[],\"default\"]\n2:" + `{"error":"$1c"}` + "\n3:" + `{"error":"$undefined"}`), "HATCH_ROW_v0", ""},
		{"Next checkpoint cleared", frame(route + "\n1d:" + `{"outcome":"ok"}` + "\n2:" + `{"checkpoint":"$@1d"}`), "HATCH_ROW_v0", ""},
		{"Next checkpoint pending", frame(route + "\n1d:" + `{"outcome":"pending"}` + "\n2:" + `{"checkpoint":"$@1d"}`), "", ""},
		{"unresolved checkpoint", frame(route + "\n2:" + `{"checkpoint":"$@1d"}`), "", ""},
		{"real error", frame(route + "\n2:" + `{"error":"denied"}`), "", ""},
		{"known version only", `{"disclosureVersion":"HATCH_ROW_v0"}`, "HATCH_ROW_v0", ""},
		{"first party offer survives another shell", frame(route), "previous_v2", ""},
		{"unknown version", frame(route + `,{"disclosureVersion":"HATCH_ROW_v9"}`), "", ""},
		{"version conflict", frame(route + `,{"disclosureVersion":"HATCH_ROW_v0"},{"disclosureVersion":"new"}`), "", ""},
		{"different text", frame(route + `,{"disclosureText":"changed"}`), "", ""},
		{"inactive dynamic form", frame(current + "\n2:" + `{"isNdaRequired":true}`), "", ""},
		{"unresolved display text", `{"disclosureText":"$18","disclosureVersion":"HATCH_ROW_v0"}`, "", ""},
		{"different terms flow", frame(route + `,{"nuxType":"NEW"}`), "", ""},
		{"extra agreement", frame(route + `,{"isNdaRequired":true}`), "", ""},
		{"native challenge", `{"challenge":true,"disclosureVersion":"HATCH_ROW_v0"}`, "", ""},
		{"no form", `<html>loading</html>`, "", ""},
		{"error document", frame(route + `,{"result":"error"}`), "", ""},
		{"rejected", `{"success":false,"disclosureVersion":"HATCH_ROW_v0"}`, "", ""},
		{"separate terms document", frame(route), "", "/access/terms"},
		{"different route", frame(route), "", "/"},
		{"partial status", frame(route + `,{"hasHatchAccess":false}`), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet {
					t.Error("unexpected write")
				}
				if tc.redirect != "" && req.URL.Path == "/access/disclosure" {
					http.Redirect(w, req, tc.redirect, http.StatusFound)
					return
				}
				io.WriteString(w, tc.document)
			})
			reg := r.NewRegistration("demo", "", "en-SG", "SG", TaskProxy{})
			reg.Existing = true
			if tc.name == "first party offer survives another shell" {
				reg.DisclosureText, reg.DisclosureVersion = "first offer", "previous_v2"
			}
			var fallback bool
			reg.Progress = func(step string) {
				if step == "terms_row_v0" {
					fallback = true
				}
			}
			page, err := r.setupPage(t.Context(), reg)
			if (err == nil) != (tc.version != "") || reg.DisclosureVersion != tc.version || fallback != (tc.version == "HATCH_ROW_v0") {
				t.Fatal("wrong offer", reg.DisclosureVersion, err)
			}
			if tc.version != "" && (!page.needsTerms() || !reg.hasDisclosure()) {
				t.Error("missing offer")
			}
			if tc.version == "current_v2" && reg.DisclosureText != "current offer" || tc.version == "previous_v2" && reg.DisclosureText != "first offer" ||
				fallback && !strings.HasPrefix(reg.DisclosureText, "继续即表示你同意 Muse 条款") {
				t.Error("changed offer")
			}
			if tc.name == "terms landing" && page.receipt.Source != "GET /access/terms" {
				t.Error("lost terms page route")
			}
		})
	}
}
