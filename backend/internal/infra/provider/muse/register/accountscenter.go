package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const accountsCenterBase = "https://accountscenter.meta.com"

// AccountsCenterState holds the short-lived GraphQL tokens for an Accounts
// Center rebind session; it is persisted encrypted in RegistrationState.
type AccountsCenterState struct {
	Cookies  []cookie `json:"cookies"`
	LSD      string   `json:"lsd"`
	Dtsg     string   `json:"dtsg"`
	Jazoest  string   `json:"jazoest"`
	Av       string   `json:"av"`
	Rev      string   `json:"rev"`
	SpinR    string   `json:"spinR"`
	SpinB    string   `json:"spinB"`
	SpinT    string   `json:"spinT"`
	Hs       string   `json:"hs"`
	S        string   `json:"s"`
	Hsi      string   `json:"hsi"`
	Dyn      string   `json:"dyn"`
	Csr      string   `json:"csr"`
	Hsdp     string   `json:"hsdp,omitempty"`
	Hblp     string   `json:"hblp,omitempty"`
	Sjsp     string   `json:"sjsp,omitempty"`
	Req      int      `json:"req"`
	KeepOld  bool     `json:"keepOld,omitempty"`
	OldEmail string   `json:"oldEmail"`
	NewEmail string   `json:"newEmail"`
	Country  string   `json:"country"`
}

type RebindResult struct {
	OldEmail      string           `json:"oldEmail"`
	NewEmail      string           `json:"newEmail"`
	BoundEmail    string           `json:"boundEmail"`
	ContactPoints []map[string]any `json:"contactPoints"`
}

func firstMatch(html string, patterns ...string) string {
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			continue
		}
		if m := re.FindStringSubmatch(html); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

func jazoest(dtsg string) string {
	sum := 0
	for _, r := range dtsg {
		sum += int(r)
	}
	return "2" + strconv.Itoa(sum)
}

func (r *Registrar) accountsCenterBaseURL() string {
	if r.accountsCenterURL != "" {
		return r.accountsCenterURL
	}
	return accountsCenterBase
}

func (r *Registrar) bootstrapAccountsCenter(ctx context.Context, reg *RegistrationState) (*AccountsCenterState, error) {
	resp, body, err := r.do(ctx, reg, http.MethodGet, r.accountsCenterBaseURL()+"/", "accountscenter_html", nil, nil)
	if err != nil {
		return nil, err
	}
	// A login or callback document is not an authenticated settings page.
	// Never consume embedded page data from an error, nor retain a signed URL.
	final := resp.Request.URL
	base, _ := url.Parse(r.accountsCenterBaseURL())
	center := base != nil && samePageOrigin(base, final)
	path := strings.TrimSuffix(final.Path, "/")
	if center && path == "/oidc/callback" {
		failure := regErr(http.StatusBadGateway, "accountscenter_callback_failed", "账号中心登录回调未完成", false)
		failure.Upstream = &UpstreamResponse{Status: resp.StatusCode, Format: upstreamResponse(resp.StatusCode, body).Format}
		return nil, failure
	}
	if (center && resp.StatusCode == http.StatusUnauthorized) || (resp.StatusCode == http.StatusOK &&
		(publicPageHost(final) == "auth.meta.com" || (center && path == "/login"))) {
		return nil, centerLoginRequired().withResponse(resp, body)
	}
	if !center || resp.StatusCode != http.StatusOK {
		return nil, regErr(resp.StatusCode, "accountscenter_bootstrap_failed", "上游请求未成功", false).withResponse(resp, body)
	}
	html := string(body)
	lsd := firstMatch(html,
		`"LSD",\[\],\{"token":"([^"]+)"`,
		`name="lsd"\s+value="([^"]+)"`,
		`value="([^"]+)"\s+name="lsd"`,
		`"lsd":"([^"]+)"`,
	)
	dtsg := firstMatch(html,
		`"DTSGInitialData",\[\],\{"token":"([^"]+)"`,
		`name="fb_dtsg"\s+value="([^"]+)"`,
		`"fb_dtsg":"([^"]+)"`,
		`"dtsg":\{"token":"([^"]+)"`,
	)
	if dtsg == "" {
		return nil, regErr(http.StatusBadGateway, "accountscenter_bootstrap_failed", "Accounts Center bootstrap 未解析到 fb_dtsg（Cookie 可能未登录或页面结构变化）", false).withResponse(resp, body)
	}
	rev := firstMatch(html, `"server_revision":(\d+)`, `"__rev":(\d+)`, `"rev":(\d+)`)
	if rev == "" {
		rev = "0"
	}
	av := "0"
	for _, c := range matchingCookies(reg.ACS.Cookies, "accountscenter.meta.com", "/api/graphql/") {
		if c.Name == "c_user" && c.Value != "" && strings.Trim(c.Value, "0123456789") == "" {
			av = c.Value
			break
		}
	}
	acs := &AccountsCenterState{
		Cookies: reg.ACS.Cookies,
		LSD:     lsd, Dtsg: dtsg, Jazoest: jazoest(dtsg), Av: av, Rev: rev, SpinR: rev,
		SpinB: firstMatch(html, `"spin_b":"([^"]+)"`),
		SpinT: firstMatch(html, `"spin_t":(\d+)`, `"__spin_t":(\d+)`),
		Hs:    firstMatch(html, `"haste_session":"([^"]+)"`, `"__hs":"([^"]+)"`),
		S:     firstMatch(html, `"__s":"([^"]+)"`, `"session_id":"([^"]+)"`),
		Hsi:   firstMatch(html, `"__hsi":"([^"]+)"`),
		Dyn:   firstMatch(html, `"__dyn":"([^"]+)"`),
		Csr:   firstMatch(html, `"__csr":"([^"]+)"`),
		Hsdp:  firstMatch(html, `"__hsdp":"([^"]+)"`),
		Hblp:  firstMatch(html, `"__hblp":"([^"]+)"`),
		Sjsp:  firstMatch(html, `"__sjsp":"([^"]+)"`),
	}
	if acs.SpinB == "" {
		acs.SpinB = "trunk"
	}
	if acs.SpinT == "" {
		acs.SpinT = strconv.FormatInt(time.Now().Unix(), 10)
	}
	if acs.Hs == "" {
		acs.Hs = "20807.HYP:accounts_center_pkg.2.1...0"
	}
	return acs, nil
}

func parseGraphQL(data []byte) (map[string]any, error) {
	text := strings.TrimSpace(string(data))
	text = strings.TrimPrefix(text, "for (;;);")
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func randomAlnum(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	buf := make([]byte, n)
	seed := time.Now().UnixNano()
	for i := range buf {
		seed = seed*6364136223846793005 + 1442695040888963407
		buf[i] = chars[int(uint64(seed>>33)%uint64(len(chars)))]
	}
	return string(buf)
}

func (r *Registrar) accountsCenterGraphQL(ctx context.Context, reg *RegistrationState, friendly, docID string, variables map[string]any, crn string) (map[string]any, error) {
	acs := reg.ACS
	if acs == nil {
		return nil, errors.New("Accounts Center 会话尚未初始化")
	}
	if crn == "" {
		crn = "comet.fx.accounts_center.contact_points_manage_default"
	}
	acs.Req++
	req := strconv.FormatInt(int64(acs.Req), 16)
	vars, _ := json.Marshal(variables)
	form := url.Values{}
	set := func(key, value string) { form.Set(key, value) }
	set("av", acs.Av)
	set("__user", "0")
	set("__a", "1")
	set("__req", req)
	set("__hs", acs.Hs)
	set("dpr", "2")
	set("__ccg", "EXCELLENT")
	set("__rev", acs.Rev)
	set("__s", acs.S)
	set("__hsi", acs.Hsi)
	set("__dyn", acs.Dyn)
	set("__csr", acs.Csr)
	for key, value := range map[string]string{"__hsdp": acs.Hsdp, "__hblp": acs.Hblp, "__sjsp": acs.Sjsp} {
		if value != "" {
			set(key, value)
		}
	}
	set("__comet_req", "8")
	set("fb_dtsg", acs.Dtsg)
	set("jazoest", acs.Jazoest)
	set("lsd", acs.LSD)
	set("__spin_r", acs.SpinR)
	set("__spin_b", acs.SpinB)
	set("__spin_t", acs.SpinT)
	set("__jssesw", "1")
	set("__crn", crn)
	set("fb_api_caller_class", "RelayModern")
	set("fb_api_req_friendly_name", friendly)
	set("server_timestamps", "true")
	set("variables", string(vars))
	set("doc_id", docID)
	headers := map[string]string{
		"x-asbd-id":          "359341",
		"x-fb-friendly-name": friendly,
		"x-fb-lsd":           acs.LSD,
		"x-fb-entry-nonce":   randomAlnum(8),
	}
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.accountsCenterBaseURL()+"/api/graphql/", "accountscenter_graphql", []byte(form.Encode()), headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, centerLoginRequired().withResponse(resp, data)
	}
	if pageRedirect(resp.StatusCode) {
		if target, err := resp.Location(); err == nil && publicPageHost(target) == "auth.meta.com" {
			return nil, centerLoginRequired().withResponse(resp, data)
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, regErr(resp.StatusCode, "accountscenter_graphql_failed", "上游请求未成功", false).withResponse(resp, data)
	}
	out, err := parseGraphQL(data)
	if err != nil {
		return nil, regErr(http.StatusBadGateway, "accountscenter_graphql_failed", "上游请求未成功", false).withResponse(resp, data)
	}
	if failure := centerResponseFailure(out); failure != nil {
		return nil, failure.withJSON(out)
	}
	return out, nil
}

func centerLoginRequired() *RegistrationError {
	return regErr(http.StatusUnauthorized, "accountscenter_login_required", "账号中心要求重新登录", false)
}

func centerIncomplete() *RegistrationError {
	return regErr(http.StatusBadGateway, "accountscenter_incomplete", "账号中心未返回完整数据，请核对实际绑定", false)
}

// Never let an explicit rejection enter the incomplete-response recovery path.
// Only a missing result can be reconciled by a separate, complete contact read.
func centerResponseFailure(out map[string]any) *RegistrationError {
	// A settings session can end after a contact change. The next request
	// may return HTTP 200 with only a redirect, not a contact snapshot.
	if len(out) == 1 && strField(out, "redirect") == "/" {
		return centerLoginRequired()
	}
	rejected := regErr(http.StatusBadRequest, "accountscenter_rejected", "账号中心拒绝了请求", false)
	if out["error"] != nil || (out["success"] != nil && !boolField(out, "success")) {
		return rejected
	}
	errs := asList(out["errors"])
	if out["errors"] != nil && errs == nil {
		return rejected
	}
	for _, raw := range errs {
		item := asMap(raw)
		code := strings.ToUpper(strField(asMap(item["extensions"]), "code"))
		if code == "UNAUTHENTICATED" || code == "LOGIN_REQUIRED" {
			return centerLoginRequired()
		}
		if item == nil || len(item) > 1 || (len(item) == 1 && !strings.EqualFold(strField(item, "message"), "Incomplete result")) {
			return rejected
		}
	}
	data := asMap(out["data"])
	if len(errs) > 0 || data == nil || boolField(out, "hasNext") {
		for _, raw := range data {
			if mutationRejected(asMap(raw)) {
				return rejected
			}
		}
		return centerIncomplete()
	}
	return nil
}

func mutationRejected(result map[string]any) bool {
	return (result["success"] != nil && !boolField(result, "success")) || result["error"] != nil || strField(result, "error_text") != ""
}

func mutationFailure(data map[string]any, key, code string) error {
	result := asMap(asMap(data["data"])[key])
	if mutationRejected(result) {
		return regErr(http.StatusBadRequest, code, "账号中心未确认操作", false).withJSON(result)
	}
	if !boolField(result, "success") {
		return centerIncomplete().withJSON(data)
	}
	return nil
}

func contactPointID(email string) string {
	return base64.StdEncoding.EncodeToString([]byte(email))
}

// An absent branch can be looked up using the alternate query. A partial
// list, however, can never establish that an address is no longer bound.
func extractContactPoints(data map[string]any) []map[string]any {
	fx := asMap(asMap(data["data"])["fxcal_settings"])
	for _, key := range []string{"contact_point_node", "node"} {
		node := asMap(fx[key])
		list, ok := node["all_contact_points"].([]any)
		if !ok || boolField(asMap(node["page_info"]), "has_next_page") {
			continue
		}
		if points := completeContactList(list); points != nil {
			return points
		}
	}
	return nil
}

func completeContactList(list []any) []map[string]any {
	out := make([]map[string]any, 0, len(list))
	seen := make(map[string]bool)
	for _, item := range list {
		point := asMap(item)
		kind := strings.TrimSpace(strField(point, "contact_point_type"))
		if kind == "" {
			return nil
		}
		if strings.EqualFold(kind, "EMAIL") {
			email := strings.ToLower(strings.TrimSpace(strField(point, "normalized_contact_point")))
			if !strings.Contains(email, "@") || seen[email] || strings.TrimSpace(strField(point, "contact_point_status")) == "" {
				return nil
			}
			seen[email] = true
		}
		out = append(out, point)
	}
	return out
}

func incompleteResponse(err error) bool {
	var failure *RegistrationError
	return errors.As(err, &failure) && failure.Code == "accountscenter_incomplete"
}

// Accounts Center opens the contact route and reads both snapshots.
// Prefer the root view. A complete management snapshot can stand in for
// an absent/partial root; never combine fragments to infer a deletion.
func (r *Registrar) FetchContactPoints(ctx context.Context, reg *RegistrationState) ([]map[string]any, error) {
	return r.fetchContactPoints(ctx, reg, false)
}

func (r *Registrar) fetchContactPoints(ctx context.Context, reg *RegistrationState, afterRemoval bool) ([]map[string]any, error) {
	if _, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterAccountOverviewContactPointsRouteResolverQuery", "9538267436210418", map[string]any{"id": "CONTACT_POINT"}, ""); err != nil && !incompleteResponse(err) {
		return nil, err
	}
	params := map[string]any{"interface": "FRL_WEB"}
	manage, manageErr := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedContactPointManageDefaultQuery", "29058405483809367", params, "")
	if manageErr != nil && !incompleteResponse(manageErr) {
		return nil, manageErr
	}
	root, rootErr := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedContactPointRootQuery", "26526896596904983", params, "")
	if rootErr != nil && !incompleteResponse(rootErr) {
		// Do not discard a complete management snapshot if the session
		// expired between the two reads. It may contradict the receipt.
		var failure *RegistrationError
		if afterRemoval && errors.As(rootErr, &failure) && failure.Code == "accountscenter_login_required" {
			if points := extractContactPoints(manage); points != nil {
				return points, nil
			}
		}
		return nil, rootErr
	}
	for _, snapshot := range []map[string]any{root, manage} {
		if points := extractContactPoints(snapshot); points != nil {
			return points, nil
		}
	}
	if rootErr != nil {
		return nil, rootErr
	}
	if manageErr != nil {
		return nil, manageErr
	}
	return nil, centerIncomplete()
}

// Never infer a destructive target from the order of contact points.
func contactMatches(points []map[string]any, email string, confirmed bool) bool {
	for _, point := range points {
		if strings.EqualFold(strField(point, "contact_point_type"), "EMAIL") &&
			strings.EqualFold(strings.TrimSpace(strField(point, "normalized_contact_point")), email) &&
			(!confirmed || strings.EqualFold(strField(point, "contact_point_status"), "CONFIRMED")) {
			return true
		}
	}
	return false
}

func contactMismatch() error {
	return regErr(http.StatusConflict, "contact_mismatch", "无法确认换绑目标，请核对 Accounts Center 中的邮箱", false)
}

// The reference WebUI restores the saved session and completes the Muse
// bootstrap before opening Accounts Center, even if Meta cookies are present.
// Imported cookie-only sessions still work without an FRL bootstrap.
func (r *Registrar) openContacts(ctx context.Context, reg *RegistrationState, log func(string)) error {
	reg.ACS = nil
	saved := reg.Cookies
	if reg.FrlAccessToken != "" {
		reg.Cookies = slices.Clone(saved)
		if err := r.bootstrapSession(ctx, reg, log); err != nil {
			reg.Cookies = saved
			return err
		}
	}
	jar := accountsCenterCookies(reg.Cookies)
	if len(jar) == 0 && reg.FrlAccessToken == "" {
		return centerLoginRequired()
	}
	reg.ACS = &AccountsCenterState{Cookies: jar}
	acs, err := r.bootstrapAccountsCenter(ctx, reg)
	reg.ACS = acs
	if err != nil {
		reg.Cookies = saved
	}
	return err
}

type EmailBinding struct {
	Email     string `json:"email"`
	Confirmed bool   `json:"confirmed"`
}

// CheckBindings only reads the account's email list. It never initiates a
// change or derives a new primary address from the order of the contacts.
func (r *Registrar) CheckBindings(ctx context.Context, reg *RegistrationState) ([]EmailBinding, error) {
	if err := r.openContacts(ctx, reg, func(string) {}); err != nil {
		return nil, err
	}
	points, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return nil, err
	}
	emails := make([]EmailBinding, 0, len(points))
	for _, v := range points {
		if strings.EqualFold(strField(v, "contact_point_type"), "EMAIL") {
			emails = append(emails, EmailBinding{Email: strings.TrimSpace(strField(v, "normalized_contact_point")), Confirmed: strings.EqualFold(strField(v, "contact_point_status"), "CONFIRMED")})
		}
	}
	return emails, nil
}

// RebindPreparation holds a verified, read-only snapshot for one start.
// It never crosses a request boundary or goes into a persisted session.
type RebindPreparation struct {
	registrar *Registrar
	state     *RegistrationState
	points    []map[string]any
}

// PrepareRebind checks the current binding before allocating a new mailbox.
func (r *Registrar) PrepareRebind(ctx context.Context, reg *RegistrationState, oldEmail string, log func(string)) (*RebindPreparation, error) {
	if log == nil {
		log = func(string) {}
	}
	if err := r.openContacts(ctx, reg, log); err != nil {
		return nil, err
	}
	points, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return nil, err
	}
	oldEmail = strings.TrimSpace(oldEmail)
	if oldEmail == "" || !contactMatches(points, oldEmail, true) {
		return nil, contactMismatch()
	}
	reg.ACS.OldEmail = oldEmail
	reg.step("contacts_ready")
	return &RebindPreparation{registrar: r, state: reg, points: points}, nil
}

func (r *Registrar) StartRebind(ctx context.Context, reg *RegistrationState, oldEmail, newEmail, country string, log func(string)) error {
	ready, err := r.PrepareRebind(ctx, reg, oldEmail, log)
	if err != nil {
		return err
	}
	return ready.Send(ctx, newEmail, country)
}

func (p *RebindPreparation) Send(ctx context.Context, newEmail, country string) error {
	r, reg := p.registrar, p.state
	acs := reg.ACS
	newEmail = strings.TrimSpace(newEmail)
	if acs == nil || reg.OTPSendAttempted || newEmail == "" || contactMatches(p.points, newEmail, false) {
		return contactMismatch()
	}
	acs.NewEmail = newEmail
	acs.Country = strings.TrimSpace(country)
	if acs.Country == "" {
		acs.Country = "SG"
	}
	reg.Email = newEmail
	review, err := r.accountsCenterGraphQL(ctx, reg, "useFXSettingsUpdateReviewTimesMutation", "38808976988746223", map[string]any{
		"client_mutation_id": uuid.NewString(), "contact_point_last_review_time": time.Now().Unix(),
		"wyli_last_review_time": nil, "payment_last_review_time": nil,
	}, "")
	if err != nil {
		return err
	}
	if err := mutationFailure(review, "xfb_meta_security_checkup_update_review_times", "accountscenter_review_failed"); err != nil {
		return err
	}
	if _, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedAddContactPointQuery", "26737353889272805", map[string]any{
		"contact_point_type": "EMAIL", "interface": "FRL_WEB", "normalized_contact_point": "",
	}, ""); err != nil {
		return err
	}
	reg.OTPSendAttempted = true
	add, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedAddContactPointMutation", "8929017267200363", map[string]any{
		"country": acs.Country, "contact_point": acs.NewEmail, "contact_point_type": "EMAIL",
		"family_device_id": "device_id_fetch_datr", "client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
	}, "")
	if err != nil {
		return err
	}
	if err := mutationFailure(add, "xfb_add_feta_contact_point", "accountscenter_add_failed"); err != nil {
		return err
	}
	reg.step("rebind_sent")
	return nil
}

// CompleteRebind verifies the new address and the chosen disposition of the old one.
func (r *Registrar) CompleteRebind(ctx context.Context, reg *RegistrationState, code string, log func(string)) (*RebindResult, error) {
	if log == nil {
		log = func(string) {}
	}
	acs := reg.ACS
	if acs == nil {
		return nil, errors.New("Accounts Center 会话尚未初始化")
	}
	if acs.OldEmail == "" || acs.NewEmail == "" || !strings.EqualFold(acs.NewEmail, reg.Email) || strings.EqualFold(acs.OldEmail, acs.NewEmail) {
		return nil, contactMismatch()
	}
	// The form is a read, not confirmation of the mutation. A partial
	// page response alone cannot establish success or consume the OTP.
	reg.step("opening_verification")
	if _, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedVerifyContactPointQuery", "34458544817123359", map[string]any{
		"contact_point_type": "EMAIL", "interface": "FRL_WEB",
	}, ""); err != nil && !incompleteResponse(err) {
		return nil, err
	}
	reg.step("verifying_target")
	verify, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedVerifyContactPointMutation", "33295109726800304", map[string]any{
		"contact_point": acs.NewEmail, "contact_point_type": "EMAIL", "pin_code": strings.TrimSpace(code),
		"family_device_id": "device_id_fetch_datr", "client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		"contact_point_source": "fx_settings",
	}, "")
	if err == nil {
		err = mutationFailure(verify, "xfb_verify_feta_contact_point", "accountscenter_verify_failed")
	}
	if err != nil && !incompleteResponse(err) {
		return nil, err
	}
	verifyErr := err
	reg.step("checking_target")
	before, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return nil, err
	}
	if !contactMatches(before, acs.NewEmail, true) || !contactMatches(before, acs.OldEmail, true) {
		if verifyErr != nil {
			return nil, verifyErr
		}
		return nil, contactMismatch()
	}
	reg.step("target_verified")
	log("verify_email OK")
	if acs.KeepOld {
		reg.step("binding_verified")
		return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: acs.NewEmail, ContactPoints: before}, nil
	}
	reg.step("removing_original")
	mutationID := "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	del, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedDeleteContactPointMutation", "9412959315500210", map[string]any{
		"contact_point_id": contactPointID(acs.OldEmail), "contact_point_type": "EMAIL",
		"client_mutation_id": mutationID,
		"family_device_id":   "device_id_fetch_datr",
	}, "")
	const operation = "xfb_delete_feta_contact_point"
	if err == nil {
		err = mutationFailure(del, operation, "accountscenter_delete_failed")
	}
	if err != nil && !incompleteResponse(err) {
		return nil, err
	}
	result := asMap(asMap(del["data"])[operation])
	echo := strField(result, "client_mutation_id")
	if err == nil {
		switch result["error_code"] {
		case nil, "", float64(0), "0":
		default:
			return nil, regErr(http.StatusBadRequest, "accountscenter_delete_failed", "账号中心未确认移除原邮箱", false).withJSON(result)
		}
		if echo != "" && echo != mutationID {
			return nil, centerIncomplete().withJSON(result)
		}
	}
	// Only a positive acknowledgement correlated to this exact removal
	// can stand in for a final read that lost its authenticated session.
	// The previous complete snapshot proved both emails were confirmed.
	receipt := err == nil && echo == mutationID
	if receipt {
		reg.step("removal_acknowledged")
	}
	reg.step("checking_final")
	points, err := r.finalBindings(ctx, reg, receipt)
	if err != nil {
		return nil, err
	}
	reg.step("original_removed")
	log("delete old contact point OK")
	reg.step("binding_verified")
	bound := acs.NewEmail
	return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: bound, ContactPoints: points}, nil
}

// Never repeat an OTP or a contact mutation. Like the reference client's
// contact_points / bound_email reads, allow a second read for a stale list.
// A conflicting snapshot always overrides receipt-only recovery.
func (r *Registrar) finalBindings(ctx context.Context, reg *RegistrationState, receipt bool) ([]map[string]any, error) {
	acs := reg.ACS
	for attempt := 0; ; attempt++ {
		points, err := r.fetchContactPoints(ctx, reg, true)
		if err == nil {
			if contactMatches(points, acs.NewEmail, true) && !contactMatches(points, acs.OldEmail, false) {
				return points, nil
			}
			receipt = false
			if attempt > 0 {
				return nil, contactMismatch()
			}
		} else {
			var failure *RegistrationError
			if !errors.As(err, &failure) {
				return nil, err
			}
			if receipt && failure.Code == "accountscenter_login_required" {
				reg.step("binding_by_receipt")
				return nil, nil
			}
			if attempt > 0 || !incompleteResponse(err) || failure.Upstream == nil {
				return nil, err
			}
			receipt = false
		}
		reg.step("checking_again")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
