package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const accountsCenterBase = "https://accountscenter.meta.com"

// AccountsCenterState holds the short-lived GraphQL tokens for an Accounts
// Center rebind session; it is persisted encrypted in RegistrationState.
type AccountsCenterState struct {
	LSD      string `json:"lsd"`
	Dtsg     string `json:"dtsg"`
	Jazoest  string `json:"jazoest"`
	Av       string `json:"av"`
	Rev      string `json:"rev"`
	SpinR    string `json:"spinR"`
	SpinB    string `json:"spinB"`
	SpinT    string `json:"spinT"`
	Hs       string `json:"hs"`
	S        string `json:"s"`
	Hsi      string `json:"hsi"`
	Dyn      string `json:"dyn"`
	Csr      string `json:"csr"`
	Req      int    `json:"req"`
	KeepOld  bool   `json:"keepOld,omitempty"`
	OldEmail string `json:"oldEmail"`
	NewEmail string `json:"newEmail"`
	Country  string `json:"country"`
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
	if resp.StatusCode != http.StatusOK {
		return nil, regErr(resp.StatusCode, "accountscenter_bootstrap_failed", fmt.Sprintf("Accounts Center 首页返回 HTTP %d: %s", resp.StatusCode, truncate(string(body), 160)), false)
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
		return nil, regErr(http.StatusBadGateway, "accountscenter_bootstrap_failed", "Accounts Center bootstrap 未解析到 fb_dtsg（Cookie 可能未登录或页面结构变化）", false)
	}
	rev := firstMatch(html, `"server_revision":(\d+)`, `"__rev":(\d+)`, `"rev":(\d+)`)
	if rev == "" {
		rev = "0"
	}
	av := "0"
	for _, c := range reg.Cookies {
		if c.Name == "c_user" && c.Value != "" {
			av = c.Value
			break
		}
	}
	acs := &AccountsCenterState{
		LSD: lsd, Dtsg: dtsg, Jazoest: jazoest(dtsg), Av: av, Rev: rev, SpinR: rev,
		SpinB: firstMatch(html, `"spin_b":"([^"]+)"`),
		SpinT: firstMatch(html, `"spin_t":(\d+)`, `"__spin_t":(\d+)`),
		Hs:    firstMatch(html, `"haste_session":"([^"]+)"`, `"__hs":"([^"]+)"`),
		S:     firstMatch(html, `"__s":"([^"]+)"`, `"session_id":"([^"]+)"`),
		Hsi:   firstMatch(html, `"__hsi":"([^"]+)"`),
		Dyn:   firstMatch(html, `"__dyn":"([^"]+)"`),
		Csr:   firstMatch(html, `"__csr":"([^"]+)"`),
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
	if resp.StatusCode != http.StatusOK {
		return nil, regErr(resp.StatusCode, "accountscenter_graphql_failed", fmt.Sprintf("%s 返回 HTTP %d: %s", friendly, resp.StatusCode, truncate(string(data), 200)), false)
	}
	out, err := parseGraphQL(data)
	if err != nil {
		return nil, regErr(http.StatusBadGateway, "accountscenter_graphql_failed", friendly+" 响应不是 JSON: "+truncate(string(data), 160), false)
	}
	if !validResponse(out) || asMap(out["data"]) == nil || boolField(out, "hasNext") {
		return nil, regErr(http.StatusBadGateway, "accountscenter_incomplete", "账号中心未返回完整数据，请核对实际绑定", false)
	}
	return out, nil
}

func mutationResult(data map[string]any, key string) (bool, string) {
	root := asMap(data["data"])
	if root == nil {
		return false, "响应缺少 data"
	}
	result := asMap(root[key])
	if result == nil {
		return false, "响应缺少 " + key
	}
	if ok := boolField(result, "success"); !ok {
		msg := strField(result, "error_text")
		if msg == "" {
			msg = strField(result, "error_message")
		}
		if msg == "" {
			msg = fmt.Sprintf("%v", result)
		}
		return false, msg
	}
	return true, ""
}

func contactPointID(email string) string {
	return base64.StdEncoding.EncodeToString([]byte(email))
}

// An absent branch can be looked up using the alternate query. A partial
// list, however, can never establish that an address is no longer bound.
func extractContactPoints(data map[string]any) ([]map[string]any, error) {
	fx := asMap(asMap(data["data"])["fxcal_settings"])
	for _, key := range []string{"contact_point_node", "node"} {
		node := asMap(fx[key])
		raw, present := node["all_contact_points"]
		if !present {
			continue
		}
		list, ok := raw.([]any)
		if !ok || boolField(asMap(node["page_info"]), "has_next_page") {
			return nil, contactMismatch()
		}
		out := make([]map[string]any, 0, len(list))
		seen := make(map[string]bool)
		for _, item := range list {
			point := asMap(item)
			kind := strings.TrimSpace(strField(point, "contact_point_type"))
			if kind == "" {
				return nil, contactMismatch()
			}
			if strings.EqualFold(kind, "EMAIL") {
				email := strings.ToLower(strings.TrimSpace(strField(point, "normalized_contact_point")))
				if !strings.Contains(email, "@") || seen[email] || strings.TrimSpace(strField(point, "contact_point_status")) == "" {
					return nil, contactMismatch()
				}
				seen[email] = true
			}
			out = append(out, point)
		}
		return out, nil
	}
	return nil, nil
}

func (r *Registrar) FetchContactPoints(ctx context.Context, reg *RegistrationState) ([]map[string]any, error) {
	for _, query := range []struct{ name, id string }{
		{"FXAccountsCenterUnifiedContactPointRootQuery", "26526896596904983"},
		{"FXAccountsCenterUnifiedContactPointManageDefaultQuery", "29058405483809367"},
	} {
		out, err := r.accountsCenterGraphQL(ctx, reg, query.name, query.id, map[string]any{"interface": "FRL_WEB"}, "")
		if err != nil {
			return nil, err
		}
		points, err := extractContactPoints(out)
		if err != nil || points != nil {
			return points, err
		}
	}
	return nil, contactMismatch()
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

func (r *Registrar) openContacts(ctx context.Context, reg *RegistrationState, log func(string)) error {
	if reg.FrlAccessToken != "" {
		if err := r.bootstrapSession(ctx, reg, log); err != nil {
			// A stored third-party Meta session can still be valid even if the
			// old frl token expired; fall back to it before giving up.
			if metaCookieHeader(reg.Cookies) == "" {
				return err
			}
			log("bootstrap with frl failed, reuse stored Meta session: " + err.Error())
		}
	} else if metaCookieHeader(reg.Cookies) == "" {
		return errors.New("账号缺少可用的 Meta 登录会话，请重新导入或登录")
	}
	acs, err := r.bootstrapAccountsCenter(ctx, reg)
	if err != nil {
		return err
	}
	reg.ACS = acs
	return nil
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

// StartRebind bootstraps Meta/Accounts Center sessions and adds the new email.
// The caller then waits for the OTP (manual or OmniMail) and calls CompleteRebind.
func (r *Registrar) StartRebind(ctx context.Context, reg *RegistrationState, oldEmail, newEmail, country string, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	if err := r.openContacts(ctx, reg, log); err != nil {
		return err
	}
	acs := reg.ACS
	acs.OldEmail = strings.TrimSpace(oldEmail)
	acs.NewEmail = strings.TrimSpace(newEmail)
	acs.Country = strings.TrimSpace(country)
	if acs.Country == "" {
		acs.Country = "SG"
	}
	reg.step("contacts_ready")
	reg.Email = acs.NewEmail
	log(fmt.Sprintf("accountscenter tokens: lsd=%v dtsg=%v av=%s rev=%s", acs.LSD != "", acs.Dtsg != "", acs.Av, acs.Rev))
	points, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return err
	}
	if acs.OldEmail == "" || acs.NewEmail == "" || !contactMatches(points, acs.OldEmail, true) || contactMatches(points, acs.NewEmail, false) {
		return contactMismatch()
	}

	// Optional review-times mutation, matching the browser's page open.
	_, _ = r.accountsCenterGraphQL(ctx, reg, "useFXSettingsUpdateReviewTimesMutation", "38808976988746223", map[string]any{
		"client_mutation_id": uuid.NewString(), "contact_point_last_review_time": time.Now().Unix(),
		"wyli_last_review_time": nil, "payment_last_review_time": nil,
	}, "")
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
	if ok, msg := mutationResult(add, "xfb_add_feta_contact_point"); !ok {
		return regErr(http.StatusBadRequest, "accountscenter_add_failed", "添加邮箱失败: "+msg, false)
	}
	reg.step("rebind_sent")
	log("add_email OK（" + acs.NewEmail + "）")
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
	if _, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedVerifyContactPointQuery", "34458544817123359", map[string]any{
		"contact_point_type": "EMAIL", "interface": "FRL_WEB",
	}, ""); err != nil {
		return nil, err
	}
	verify, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedVerifyContactPointMutation", "33295109726800304", map[string]any{
		"contact_point": acs.NewEmail, "contact_point_type": "EMAIL", "pin_code": strings.TrimSpace(code),
		"family_device_id": "device_id_fetch_datr", "client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		"contact_point_source": "fx_settings",
	}, "")
	if err != nil {
		return nil, err
	}
	if ok, msg := mutationResult(verify, "xfb_verify_feta_contact_point"); !ok {
		return nil, regErr(http.StatusBadRequest, "accountscenter_verify_failed", "验证新邮箱失败: "+msg, false)
	}
	reg.step("target_verified")
	log("verify_email OK")
	before, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return nil, err
	}
	if !contactMatches(before, acs.NewEmail, true) || !contactMatches(before, acs.OldEmail, true) {
		return nil, contactMismatch()
	}
	if acs.KeepOld {
		reg.step("binding_verified")
		return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: acs.NewEmail, ContactPoints: before}, nil
	}
	del, err := r.accountsCenterGraphQL(ctx, reg, "FXAccountsCenterUnifiedDeleteContactPointMutation", "9412959315500210", map[string]any{
		"contact_point_id": contactPointID(acs.OldEmail), "contact_point_type": "EMAIL",
		"client_mutation_id": "mutation_id_" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		"family_device_id":   "device_id_fetch_datr",
	}, "")
	if err != nil {
		return nil, err
	}
	if ok, msg := mutationResult(del, "xfb_delete_feta_contact_point"); !ok {
		return nil, regErr(http.StatusBadRequest, "accountscenter_delete_failed", "删除旧邮箱失败: "+msg, false)
	}
	reg.step("original_removed")
	log("delete old contact point OK（" + acs.OldEmail + "）")
	points, err := r.FetchContactPoints(ctx, reg)
	if err != nil {
		return nil, err
	}
	if !contactMatches(points, acs.NewEmail, true) || contactMatches(points, acs.OldEmail, false) {
		return nil, contactMismatch()
	}
	reg.step("binding_verified")
	bound := acs.NewEmail
	return &RebindResult{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, BoundEmail: bound, ContactPoints: points}, nil
}
