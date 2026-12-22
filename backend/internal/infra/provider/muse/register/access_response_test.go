package register

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Only decision fields from the two main_app captures; no account data.
const admittedSnapshot = `{"result":"success","resolvedDestination":"main_app","status":{"waitlistStatus":"admitted","ccvStatus":"not_required","isTosAccepted":true,"isGeoGated":true,"hasHatchAccess":true,"hasCompletedActivation":true,"hasClearedAcquisition":true,"hasProvisionedVm":true}}`

func TestAccessEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body, outcome, verification, code string
	}{
		{"admitted", admittedSnapshot, "PRODUCT", "", ""},
		{"waitlist plus CCV", `{"result":"success","resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"ccvStatus":"ccv_required","isGeoGated":true,"isTosAccepted":false,"waitlistStatus":null}}`, "WAITLIST", "ccv", ""},
		{"login waitlist before terms", `{"resolvedDestination":"waitlist","status":{"waitlistStatus":"waitlisted","hasHatchAccess":true,"ccvStatus":"not_required","isTosAccepted":false}}`, "WAITLIST", "", ""},
		{"waitlist phone verification", `{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false,"checkpointType":"phone_verification","isTosAccepted":false}}`, "AGE_CHECKPOINT", "phone", ""},
		{"not cleared", strings.Replace(admittedSnapshot, `"hasHatchAccess":true`, `"hasHatchAccess":false`, 1), "FAIL", "", "geo_blocked"},
		{"not admitted", strings.Replace(admittedSnapshot, "admitted", "unknown", 1), "FAIL", "", "geo_blocked"},
		{"pending activation", strings.Replace(admittedSnapshot, `"hasCompletedActivation":true`, `"hasCompletedActivation":false`, 1), "FAIL", "", "geo_blocked"},
		{"explicit verification", strings.Replace(admittedSnapshot, "not_required", "ccv_required", 1), "AGE_CHECKPOINT", "ccv", ""},
		{"age subtype", `{"resolvedDestination":"main_app","status":{"hasHatchAccess":true,"checkpointType":"age_verification"}}`, "AGE_CHECKPOINT", "age", ""},
		{"phone subtype", `{"resolvedDestination":"activation","status":{"hasHatchAccess":true,"checkpointType":"phone_verification","isTosAccepted":false}}`, "AGE_CHECKPOINT", "phone", ""},
		{"rejected envelope", `{"success":false,"resolvedDestination":"main_app","status":{"hasHatchAccess":true}}`, "FAIL", "", "muse_access_failed"},
		{"nested error", `{"error":{"code":"denied"},"access":{"resolvedDestination":"main_app","status":{"hasHatchAccess":true}}}`, "FAIL", "", "muse_access_failed"},
		{"not a snapshot", `<html><title>Loading</title></html>`, "FAIL", "", "muse_access_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/access" {
					t.Error("unexpected request")
				}
				io.WriteString(w, tc.body)
			})
			reg := &RegistrationState{Existing: true, TaskProxy: &TaskProxy{}}
			err := r.checkRegistrationAccess(t.Context(), reg, true)
			code := ""
			if err != nil {
				if e, ok := err.(*RegistrationError); ok {
					code = e.Code
				} else {
					t.Fatal(err)
				}
			}
			if string(reg.Outcome) != tc.outcome || reg.AccessResponse == nil || reg.AccessResponse.Verification.Kind != tc.verification || code != tc.code {
				t.Fatal(reg.Outcome, reg.Checkpoint, code)
			}
		})
	}
}

func TestRSCFragmentsStayWithinAResponse(t *testing.T) {
	page := func(parts ...string) string {
		var html strings.Builder
		for _, part := range parts {
			frame, _ := json.Marshal([]any{1, part})
			html.WriteString("<script>self.__next_f.push(" + string(frame) + ")</script>")
		}
		return html.String()
	}
	for _, body := range []string{
		page("a:"+admittedSnapshot[:29], admittedSnapshot[29:103], admittedSnapshot[103:]),
		page(`q:{"note":"}\"</script>","resolvedDestination":"main_app","status":{"hasHatchAccess":true}}`),
	} {
		dest, status, raw := parseAccessSnapshot(body)
		if dest != "main_app" || !validAccessSnapshot(dest, status) || !json.Valid([]byte(raw)) {
			t.Fatal("lost split decision", dest)
		}
	}
	for _, body := range []string{
		page(`a:{"resolvedDestination":"main_app"}`, `b:{"status":{"hasHatchAccess":true}}`),
		page("a:"+admittedSnapshot+"\n", `b:{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}`),
		page("a:"+admittedSnapshot) + `<script type="application/json">{"resolvedDestination":"waitlist","status":{"hasHatchAccess":false}}</script>`,
		page("a:{}") + `<script type="application/json">{"success":false,"access":` + admittedSnapshot + `}</script>`,
	} {
		if validAccessSnapshot(parseAccessStatus(body)) {
			t.Error("cannot merge or guess between two components")
		}
	}
	text, version := parseDisclosure(page(`a:{"disclosureText":"Terms \"one\" and `, `two","disclosureVersion":"v2"}`))
	if text != `Terms "one" and two` || version != "v2" {
		t.Fatal("lost paired disclosure", text, version)
	}
}

func TestDisclosureUsesOneCurrentOffer(t *testing.T) {
	for _, tc := range []struct{ name, html, body, version string }{
		{"HTML fragment", `<html>"disclosureText":"current","disclosureVersion":"v2"</html>`, "current", "v2"},
		{"JSON", `{"disclosureVersion":"v2","disclosureText":"please \"confirm\""}`, `please "confirm"`, "v2"},
		{"different components", `[{"disclosureText":"current"},{"disclosureVersion":"v2"}]`, "", ""},
		{"different offers", `[{"disclosureText":"old","disclosureVersion":"v1"},{"disclosureText":"current","disclosureVersion":"v2"}]`, "", ""},
		{"error", `{"success":false,"disclosureText":"invalid","disclosureVersion":"v2"}`, "", ""},
		{"duplicate version", `{"disclosureVersion":"v1","disclosureText":"current","disclosureVersion":"v2"}`, "", ""},
		{"split RSC", `<script>self.__next_f.push([1,"q:{\"disclosureTe"])</script><script>self.__next_f.push([1,"xt\":\"current\",\"disclosureVersion\":\"v2\"}"])</script>`, "current", "v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, version := parseDisclosure(tc.html)
			if body != tc.body || version != tc.version {
				t.Fatal("wrong disclosure pair")
			}
		})
	}
}

func TestAccessVerificationRouteIsAgeCheckpoint(t *testing.T) {
	for _, body := range []string{
		`<html><body>loading verification</body></html>`,
		`<script>self.__next_f.push([1,"{\"resolvedDestination\":\"main_app\",\"status\":{\"ccvStatus\":\"ccv_required\",\"hasHatchAccess\":false}}"])</script>`,
		`{"resolvedDestination":"main_app","status":{"hasHatchAccess":false}}`,
	} {
		r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/access" {
				http.Redirect(w, req, "/access/verification", http.StatusFound)
				return
			}
			if req.URL.Path != "/access/verification" {
				t.Fatalf("unexpected request %s", req.URL.Path)
			}
			_, _ = io.WriteString(w, body)
		})
		reg := &RegistrationState{Existing: true, TaskProxy: &TaskProxy{}}
		if err := r.checkRegistrationAccess(t.Context(), reg, true); err != nil {
			t.Fatal(err)
		}
		if reg.Outcome != "AGE_CHECKPOINT" || reg.Checkpoint != "age" || reg.AccessResponse == nil || reg.AccessResponse.Verification.Kind != "age" {
			t.Fatalf("wrong verification decision: %s %s %#v", reg.Outcome, reg.Checkpoint, reg.AccessResponse)
		}
	}
}
