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
		return nil, failure.withResponse(resp, body)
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
	var out map[string]any
	if err := json.Unmarshal(unframeJSON(data), &out); err != nil {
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
	failed := func(problem *RegistrationError) error {
		failure := problem.withResponse(resp, data)
		failure.Upstream.Source = "POST /api/graphql/ · " + friendly
		return failure
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, failed(centerLoginRequired())
	}
	if pageRedirect(resp.StatusCode) {
		if target, err := resp.Location(); err == nil && publicPageHost(target) == "auth.meta.com" {
			return nil, failed(centerLoginRequired())
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, failed(regErr(resp.StatusCode, "accountscenter_graphql_failed", "上游请求未成功", false))
	}
	out, err := parseGraphQL(data)
	if err != nil {
		return nil, failed(regErr(http.StatusBadGateway, "accountscenter_graphql_failed", "上游请求未成功", false))
	}
	if failure := centerOperationFailure(out, friendly, variables); failure != nil {
		return nil, failed(failure)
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
	if out["data"] == nil && strField(out, "redirect") == "/" {
		return centerLoginRequired()
	}
	if centerAuthError(asMap(out["error"])) {
		return centerLoginRequired()
	}
	rejected := regErr(http.StatusBadRequest, "accountscenter_rejected", "账号中心拒绝了请求", false)
	if responseErrorFields(out) || hasVerificationStep(out["redirect"]) || (out["success"] != nil && !boolField(out, "success")) {
		return rejected
	}
	errs := asList(out["errors"])
	if out["errors"] != nil && errs == nil {
		return rejected
	}
	for _, raw := range errs {
		item := asMap(raw)
		if centerAuthError(item) {
			return centerLoginRequired()
		}
		if item == nil || len(item) > 1 || (len(item) == 1 && !strings.EqualFold(strField(item, "message"), "Incomplete result")) {
			return rejected
		}
	}
	data := asMap(out["data"])
	// Route, forms and contact-list queries can return HTTP 200 with an
	// explicit denial. Do not treat it as a missing list or a usable form,
	// even when GraphQL marks the response as partial.
	route := asMap(data["fx_accounts_center_route_requirement"])
	fx := asMap(data["fxcal_settings"])
	if route["can_user_access_unified_contact_point_settings"] == false || data["xfb_is_feta_account_eligible_for_flow"] == false ||
		centerResultRejected(route) || centerResultRejected(fx) || centerResultRejected(asMap(fx["contact_point_node"])) || centerResultRejected(asMap(fx["node"])) {
		return rejected
	}
	final, hasFinal := asMap(out["extensions"])["is_final"]
	next, hasNext := out["hasNext"]
	if len(errs) > 0 || data == nil || (hasNext && next != false) || (hasFinal && final != true) {
		for _, raw := range data {
			if centerResultRejected(asMap(raw)) {
				return rejected
			}
		}
		return centerIncomplete()
	}
	return nil
}

func centerAuthError(item map[string]any) bool {
	for _, location := range []map[string]any{item, asMap(item["extensions"])} {
		switch strings.ToUpper(strings.TrimSpace(strField(location, "code"))) {
		case "UNAUTHENTICATED", "LOGIN_REQUIRED":
			return true
		}
	}
	return false
}

func centerResultRejected(result map[string]any) bool {
	return (result["success"] != nil && !boolField(result, "success")) || responseHasError(result)
}

const (
	centerReview = "useFXSettingsUpdateReviewTimesMutation"
	centerAdd    = "FXAccountsCenterUnifiedAddContactPointMutation"
	centerVerify = "FXAccountsCenterUnifiedVerifyContactPointMutation"
	centerDelete = "FXAccountsCenterUnifiedDeleteContactPointMutation"
	centerManage = "FXAccountsCenterUnifiedContactPointManageDefaultQuery"
	centerRoot   = "FXAccountsCenterUnifiedContactPointRootQuery"
	deleteResult = "xfb_delete_feta_contact_point"
)

var centerMutations = map[string]struct{ field, code string }{
	centerReview: {"xfb_meta_security_checkup_update_review_times", "accountscenter_review_failed"},
	centerAdd:    {"xfb_add_feta_contact_point", "accountscenter_add_failed"},
	centerVerify: {"xfb_verify_feta_contact_point", "accountscenter_verify_failed"},
	centerDelete: {deleteResult, "accountscenter_delete_failed"},
}

// HTTP success, GraphQL completeness and the operation result are distinct.
// A contradictory receipt must never fall through to incomplete-read recovery.
func centerOperationFailure(out map[string]any, operation string, variables map[string]any) *RegistrationError {
	failure := centerResponseFailure(out)
	if failure == nil && (operation == centerManage || operation == centerRoot) && extractContactPoints(out) == nil {
		return regErr(http.StatusBadGateway, "accountscenter_list_incomplete", "联系方式列表缺失或不完整", false)
	}
	rule, mutation := centerMutations[operation]
	if failure != nil && failure.Code != "accountscenter_incomplete" {
		return failure
	}
	if !mutation {
		if strings.HasSuffix(operation, "Mutation") {
			return centerIncomplete()
		}
		return failure
	}
	result := asMap(asMap(out["data"])[rule.field])
	parts := []map[string]any{result}
	if nested := result["add_cp_result"]; nested != nil {
		parts = append(parts, asMap(nested))
	}
	expectedID := strField(variables, "client_mutation_id")
	expectedAddress := strings.TrimSpace(strField(variables, "contact_point"))
	for _, part := range parts {
		if centerResultRejected(part) {
			return regErr(http.StatusBadRequest, rule.code, "账号中心未确认操作", false)
		}
		echo := part["client_mutation_id"]
		address := strings.TrimSpace(strField(part, "normalized_contact_point"))
		if (echo != nil && echo != "" && echo != expectedID) ||
			(expectedAddress != "" && part["normalized_contact_point"] != nil && !strings.EqualFold(address, expectedAddress)) {
			return regErr(http.StatusConflict, "accountscenter_receipt_mismatch", "回执与本次操作不一致", false)
		}
	}
	if failure != nil {
		return failure
	}
	for _, part := range parts {
		if !boolField(part, "success") {
			return centerIncomplete()
		}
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
		page := asMap(node["page_info"])
		if !ok || (node["page_info"] != nil && (page == nil || page["has_next_page"] != false)) {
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
			local, domain, _ := strings.Cut(email, "@")
			if local == "" || domain == "" || strings.Contains(domain, "@") || strings.ContainsAny(email, "*•… \t\r\n") ||
				seen[email] || strings.TrimSpace(strField(point, "contact_point_status")) == "" {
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
	return errors.As(err, &failure) && (failure.Code == "accountscenter_incomplete" || failure.Code == "accountscenter_list_incomplete")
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
	manage, manageErr := r.accountsCenterGraphQL(ctx, reg, centerManage, "29058405483809367", params, "")
	if manageErr != nil && !incompleteResponse(manageErr) {
		return nil, manageErr
	}
	root, rootErr := r.accountsCenterGraphQL(ctx, reg, centerRoot, "26526896596904983", params, "")
	if rootErr != nil && !incompleteResponse(rootErr) {
		// Do not discard a complete management snapshot if the session
		// expired between the two reads.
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

// Presence and confirmation use the same normalization as list validation.
// A present but unconfirmed address is not evidence that it was removed.
func emailBinding(point map[string]any) (EmailBinding, bool) {
	if !strings.EqualFold(strings.TrimSpace(strField(point, "contact_point_type")), "EMAIL") {
		return EmailBinding{}, false
	}
	return EmailBinding{
		Email:     strings.TrimSpace(strField(point, "normalized_contact_point")),
		Confirmed: strings.EqualFold(strings.TrimSpace(strField(point, "contact_point_status")), "CONFIRMED"),
	}, true
}

func contactMatches(points []map[string]any, email string, confirmed bool) bool {
	for _, point := range points {
		if binding, ok := emailBinding(point); ok && strings.EqualFold(binding.Email, email) && (!confirmed || binding.Confirmed) {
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
		if binding, ok := emailBinding(v); ok {
			emails = append(emails, binding)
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
	_, err := r.accountsCenterGraphQL(ctx, reg, centerReview, "38808976988746223", map[string]any{
		"client_mutation_id": uuid.NewString(), "contact_point_last_review_time": time.Now().Unix(),
		"wyli_last_review_time": nil, "payment_last_review_time": nil,
	}, "")
	if err != nil {
		return err
	}
	if _, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedAddContactPointQuery", "26737353889272805", map[string]any{
		"contact_point_type": "EMAIL", "interface": "FRL_WEB", "normalized_contact_point": "",
	}, ""); err != nil {
		return err
	}
	reg.OTPSendAttempted = true
	_, err = r.accountsCenterGraphQL(ctx, reg, centerAdd, "8929017267200363", map[string]any{
		"country": acs.Country, "contact_point": acs.NewEmail, "contact_point_type": "EMAIL",
		"family_device_id": "device_id_fetch_datr", "client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
	}, "")
	if err != nil {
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
	_, err := r.accountsCenterGraphQL(ctx, reg, centerVerify, "33295109726800304", map[string]any{
		"contact_point": acs.NewEmail, "contact_point_type": "EMAIL", "pin_code": strings.TrimSpace(code),
		"family_device_id": "device_id_fetch_datr", "client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		"contact_point_source": "fx_settings",
	}, "")
	if err != nil && !incompleteResponse(err) {
		return nil, err
	}
	verifyErr := err
	reg.step("checking_target")
	before, err := r.contactsAfterChange(ctx, reg, false)
	if err != nil {
		var problem *RegistrationError
		if verifyErr != nil && errors.As(err, &problem) && problem.Code == "contact_mismatch" {
			return nil, verifyErr
		}
		return nil, err
	}
	oldPresent := contactMatches(before, acs.OldEmail, false)
	if (acs.KeepOld || oldPresent) && !contactMatches(before, acs.OldEmail, true) {
		return nil, contactMismatch()
	}
	reg.step("target_verified")
	log("verify_email OK")
	if acs.KeepOld {
		reg.step("binding_verified")
		return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: acs.NewEmail, ContactPoints: before}, nil
	}
	if !oldPresent {
		// The requested end state may already be visible. Confirm it with
		// another complete read, never issue a deletion for an absent address.
		return r.confirmRemoval(ctx, reg, log)
	}
	reg.step("removing_original")
	mutationID := "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	del, err := r.accountsCenterGraphQL(ctx, reg, centerDelete, "9412959315500210", map[string]any{
		"contact_point_id": contactPointID(acs.OldEmail), "contact_point_type": "EMAIL",
		"client_mutation_id": mutationID,
		"family_device_id":   "device_id_fetch_datr",
	}, "")
	if err != nil && !incompleteResponse(err) {
		return nil, err
	}
	if err == nil {
		result := asMap(asMap(del["data"])[deleteResult])
		if strField(result, "client_mutation_id") == mutationID {
			// Both addresses were verified above. A matching success receipt
			// proves removal; no further Accounts Center requests are needed.
			reg.step("removal_acknowledged")
			return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: acs.NewEmail}, nil
		}
	}
	return r.confirmRemoval(ctx, reg, log)
}

func (r *Registrar) confirmRemoval(ctx context.Context, reg *RegistrationState, log func(string)) (*RebindResult, error) {
	acs := reg.ACS
	reg.step("checking_final")
	points, err := r.contactsAfterChange(ctx, reg, true)
	if err != nil {
		return nil, err
	}
	reg.step("original_removed")
	log("original contact point absent")
	reg.step("binding_verified")
	return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: acs.NewEmail, ContactPoints: points}, nil
}

// A replica can lag either mutation. Retry only a read, never a code
// submission or removal. Even a pending old address still counts as present.
func (r *Registrar) contactsAfterChange(ctx context.Context, reg *RegistrationState, afterRemoval bool) ([]map[string]any, error) {
	acs := reg.ACS
	for attempt := 0; ; attempt++ {
		points, err := r.fetchContactPoints(ctx, reg, afterRemoval)
		if err == nil {
			if contactMatches(points, acs.NewEmail, true) && (!afterRemoval || !contactMatches(points, acs.OldEmail, false)) {
				return points, nil
			}
			if attempt > 0 {
				return nil, contactMismatch()
			}
		} else {
			var failure *RegistrationError
			if attempt > 0 || !errors.As(err, &failure) || failure.Code != "accountscenter_incomplete" {
				return nil, err
			}
		}
		reg.step("checking_again")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
