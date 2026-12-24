package register

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand"
	"regexp"
	"strings"
	"time"
)

// PoW 载荷的 [5]/[6] 是一对固定值：Cloudflare challenge-platform 注入的 JSD
// 脚本地址，以及该脚本的哈希。两者必须成对——地址换了哈希没换（或反之）就是
// 伪造痕迹，因此不能像此处早期实现那样「随机挑一个脚本配构建号」。
//
// 取自 2026-10-16 抓包：4 次握手（seq1/2/31/32）完全一致。CF 轮换该脚本时
// 需要同步更新这两个值。
const (
	powJSDURL    = "https://chatgpt.com/cdn-cgi/challenge-platform/scripts/jsd/api.js?onload=jsdOnload"
	powJSDDigest = "35feeb1b19497fee44ca7964f47ec8f571d87a70"
)

var (
	// dataBuildRE 匹配 <html data-build="prod-<sha>">。
	// 上游把构建号直接写在根元素上，这是 OAI-Client-Version 的真值来源。
	dataBuildRE = regexp.MustCompile(`(?is)<html[^>]*data-build=["']([^"']*)["']`)

	// webBuildNumberRE 匹配 statsig 载荷里的 web_build_number，即
	// OAI-Client-Build-Number 的真值来源。它只出现在 HTML 内联脚本中，
	// 且被 JSON 转义，因此两种引号形式都要覆盖。
	webBuildNumberRE = regexp.MustCompile(`web_build_number\\?"?\s*:\s*([0-9]+)`)

	// scriptPathBuildRE 匹配 c/<hash>/_ 形式的脚本路径，旧版 HTML 把构建号放在这里。
	scriptPathBuildRE = regexp.MustCompile(`c/[^/]*/_`)
	scriptSrcRE       = regexp.MustCompile(`(?is)<script[^>]+src=["']([^"']+)["']`)
)

// parseDataBuild 从 bootstrap 的 HTML 中提取构建标识。
//
// 取值同时用于 OAI-Client-Version 头与日志，因此必须取自同一份 HTML：上游边缘
// 同时在线多个构建，若各取各的就会拼出「头说 A 版本、指纹说 B 版本」这种服务端
// 可识别的矛盾身份。优先取脚本路径里的构建号，其次取根元素上的 data-build。
func parseDataBuild(html string) string {
	for _, match := range scriptSrcRE.FindAllStringSubmatch(html, -1) {
		if hit := scriptPathBuildRE.FindString(match[1]); hit != "" {
			return hit
		}
	}
	if match := dataBuildRE.FindStringSubmatch(html); len(match) > 1 {
		return match[1]
	}
	return ""
}

// parseWebBuildNumber 从 bootstrap 的 HTML 中提取 statsig 的 web_build_number。
// 找不到时返回空串，调用方应保留原有构建号而不是写入空值。
func parseWebBuildNumber(html string) string {
	if match := webBuildNumberRE.FindStringSubmatch(html); len(match) > 1 {
		return match[1]
	}
	return ""
}

func buildLegacyRequirementsToken(hw hardwareIdentity, userAgent string) string {
	return buildLegacyRequirementsTokenWithSID(hw, userAgent, newRegisterUUID())
}

func buildLegacyRequirementsTokenWithSID(hw hardwareIdentity, userAgent, sid string) string {
	config := buildPOWConfigWithSID(hw, userAgent, sid)
	return "gAAAAAC" + base64.StdEncoding.EncodeToString(mustMarshal(config)) + "~S"
}

func buildProofToken(hw hardwareIdentity, seed, difficulty, userAgent string) (string, error) {
	return buildProofTokenWithSID(hw, seed, difficulty, userAgent, newRegisterUUID())
}

func buildProofTokenWithSID(hw hardwareIdentity, seed, difficulty, userAgent, sid string) (string, error) {
	config := buildPOWConfigWithSID(hw, userAgent, sid)
	answer, solved := powGenerate(seed, difficulty, config, powMaxAttempts)
	if !solved {
		return "", fmt.Errorf("failed to solve proof token: difficulty=%s", difficulty)
	}
	// Upstream appends the "~S" marker to every solved proof token: it shows up on
	// the finalize request body and on the OpenAI-Sentinel-Proof-Token header of
	// every ping/conversation call. The requirements token (gAAAAAC) has no marker.
	return "gAAAAAB" + answer + "~S", nil
}

// buildPOWConfig renders the PoW probe array. hw is the same machine identity the
// sentinel fingerprint and client_contextual_info are built from, so the screen
// sum (index 0) and core count (index 16) cannot disagree with them.
func buildPOWConfig(hw hardwareIdentity, userAgent string) []any {
	return buildPOWConfigWithSID(hw, userAgent, newRegisterUUID())
}

// buildPOWConfigWithSID renders the fingerprint probe array consumed by the
// Sentinel SDK. Indices 5..17 follow the current Python protocol reference:
// the versioned sentinel.openai.com SDK URL, a null build id, language list,
// iframe/top-level SID and browser feature flags. The same SID must be reused
// for every flow served by one Sentinel SDK instance.
func buildPOWConfigWithSID(hw hardwareIdentity, userAgent, sid string) []any {
	now := time.Now()
	pageUptimeMillis := float64(time.Since(powProcessStart).Nanoseconds()) / 1e6
	timeOriginMillis := float64(now.UnixNano())/1e6 - pageUptimeMillis
	// These probe pools mirror the SDK JS sandbox used by the current Python
	// reference runner: script/build slots are null, navigator sampling returns
	// "undefined", and document/window samples come from the sandbox surface.
	return []any{
		hw.Resolution[0] + hw.Resolution[1],
		powLocalTimeString(now),
		4294967296,
		rand.Intn(100),
		userAgent,
		nil,
		nil,
		powLocaleTag,
		powLocaleList,
		rand.Intn(6),
		"undefined",
		randomChoice(powDocumentKeys()),
		randomChoice(powWindowKeys()),
		pageUptimeMillis,
		sid,
		"",
		hw.Core,
		timeOriginMillis,
		0, 0, 0, 0, 0, 0, 0,
	}
}

func powDocumentKeys() []string {
	return []string{
		"readyState", "hidden", "visibilityState", "referrer", "URL", "documentURI",
		"location", "cookie", "title", "characterSet", "contentType", "scripts",
		"currentScript", "documentElement", "body", "head", "createElement",
		"createElementNS", "createDocumentFragment", "createTextNode", "createComment",
		"querySelector", "querySelectorAll", "getElementById", "getElementsByTagName",
		"getElementsByClassName", "addEventListener", "removeEventListener", "dispatchEvent",
	}
}

// powWindowKeys 是 window 属性探针池。
//
// 取值覆盖 2026-10-16 抓包 4 次握手里出现过的 history / cancelAnimationFrame /
// opener / onpointermove。
func powWindowKeys() []string {
	return []string{
		"console", "setTimeout", "clearTimeout", "setInterval", "clearInterval", "queueMicrotask",
		"Promise", "URL", "URLSearchParams", "Math", "Date", "JSON", "Array", "Object", "String",
		"Number", "Boolean", "RegExp", "Function", "Symbol", "Reflect", "Proxy", "Error",
		"TypeError", "RangeError", "ReferenceError", "SyntaxError", "Map", "Set", "WeakMap",
		"WeakSet", "Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array", "Float32Array", "Float64Array", "ArrayBuffer", "DataView",
		"TextEncoder", "TextDecoder", "btoa", "atob", "unescape", "encodeURIComponent",
		"decodeURIComponent", "encodeURI", "decodeURI", "parseInt", "parseFloat", "isFinite",
		"isNaN", "NaN", "Infinity", "undefined", "Intl", "crypto", "performance", "screen",
		"navigator", "history", "localStorage", "sessionStorage", "innerWidth", "innerHeight",
		"outerWidth", "outerHeight", "devicePixelRatio", "scrollX", "scrollY", "pageXOffset",
		"pageYOffset", "requestAnimationFrame", "cancelAnimationFrame", "requestIdleCallback",
		"cancelIdleCallback", "getComputedStyle", "matchMedia", "Event", "CustomEvent",
		"MessageChannel", "chrome", "CSS", "indexedDB", "fetch", "postMessage",
		"addEventListener", "removeEventListener", "dispatchEvent", "origin", "location",
		"document", "window", "self", "globalThis", "top", "parent", "frames", "name",
		"opener", "closed", "length", "status", "closed",
	}
}

// powReactContainerKey 生成 document 探针里的 react 容器 key。
//
// 真实取值形如 __reactContainer$<后缀>，后缀来自 react-dom 的
//
//	randomKey = Math.random().toString(36).slice(2)
//
// 即 0-9a-z 的 base36 串，长度 10-11 位（合起来约 97% 的概率），9 位约 0.7%。
// 这里按身份种子派生：同一账号的多次握手必须报出同一个 key（后缀在同一页面里
// 恒定），不同账号得到不同后缀。位数与字符集都必须贴合真实分布——固定成较短的
// 串会落在真实取值几乎不会出现的区间里。
func powReactContainerKey(seed string) string {
	return "__reactContainer$" + powReactSuffix(seed, "react-container")
}

// powReactListeningKey 生成 document 探针里的 react 事件监听标记。
//
// react-dom 里它是 listeningMarker = "_reactListening" + Math.random().toString(36).slice(2)，
// 与 randomKey 是**两次独立的** Math.random() 调用，因此同一页面里两个后缀必然不同。
// 这里同样按身份派生（两个种子不同，派生结果自然不同）。
func powReactListeningKey(seed string) string {
	return "_reactListening" + powReactSuffix(seed, "react-listening")
}

func powReactResourcesKey(seed string) string {
	return "__reactResources$" + powReactSuffix(seed, "react-resources")
}

// powReactSuffix 按种子派生一个 base36 后缀，长度落在真实分布的主区间内。
//
// 取 11 位：真实分布里 10-11 位合计约 97%，11 位是其中更常见的一档。这里不逐次
// 随机而是按种子固定，因为后缀在一次页面加载内必须恒定。
func powReactSuffix(seed, purpose string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(purpose))
	sum := h.Sum64()
	suffix := make([]byte, 11)
	for i := range suffix {
		suffix[i] = alphabet[sum%uint64(len(alphabet))]
		sum /= uint64(len(alphabet))
	}
	return string(suffix)
}

// PoW 载荷中的语言与时间必须与请求其余部分保持同一身份。
//
// 请求体用 util.OutboundTimeZoneName / regTimezoneOffsetMinutes(now)，
// 请求头用 regLocaleTag / util.OutboundAcceptLanguage；此处三者同源。
// 若任何一处回落到别的语言或时区（哪怕是偏移量写死导致的换季错位），
// 同一份身份就会自报不同的语言与时区，构成可识别的矛盾信号。
const (
	powLocaleTag  = regLocaleTag
	powLocaleList = regLocaleList
)

// outboundTimezoneOffsetMinutes 返回当前时刻发往上游的 UTC 偏移（分钟）。
//
// 必须按时刻算而不是写死：太平洋时区换季时会从 -480 变成 -420，
// 写死一个值会让「timezone 名」与「偏移量」在换季后互相矛盾。
func outboundTimezoneOffsetMinutes() int {
	return regTimezoneOffsetMinutes(time.Now())
}

// powProcessStart 是 PoW 载荷中 performance.now 近似的单调基准。
var powProcessStart = time.Now()

// powLocalTimeString 生成与请求时区一致的本地时间字符串。
func powLocalTimeString(now time.Time) string {
	local := now.In(regPacificLocation())
	_, offset := local.Zone()
	label := "Pacific Standard Time"
	if offset != -8*3600 {
		label = "Pacific Daylight Time"
	}
	return local.Format("Mon Jan 02 2006 15:04:05") + " " + formatGMTOffset(offset) + " (" + label + ")"
}

// formatGMTOffset 把秒级偏移格式化成 "GMT-0700" 这样的字符串。
func formatGMTOffset(offsetSeconds int) string {
	sign := "+"
	if offsetSeconds < 0 {
		sign = "-"
		offsetSeconds = -offsetSeconds
	}
	return fmt.Sprintf("GMT%s%02d%02d", sign, offsetSeconds/3600, (offsetSeconds%3600)/60)
}

// powNavigatorKeys 构造 navigator 探针池，使 hardwareConcurrency 探针的取值
// 与载荷核数字段一致。
func powNavigatorKeys(core int) []string {
	keys := []string{
		"registerProtocolHandler−function registerProtocolHandler() { [native code] }",
		"storage−[object StorageManager]", "locks−[object LockManager]", "appCodeName−Mozilla",
		"permissions−[object Permissions]", "share−function share() { [native code] }", "webdriver−false",
		"managed−[object NavigatorManagedData]", "canShare−function canShare() { [native code] }",
		"vendor−Google Inc.", "mediaDevices−[object MediaDevices]", "vibrate−function vibrate() { [native code] }",
		"storageBuckets−[object StorageBucketManager]", "mediaCapabilities−[object MediaCapabilities]",
		"cookieEnabled−true", "virtualKeyboard−[object VirtualKeyboard]", "product−Gecko",
		"productSub−20030107", "setAppBadge−function setAppBadge() { [native code] }",
		"presentation−[object Presentation]", "onLine−true", "mimeTypes−[object MimeTypeArray]",
		"credentials−[object CredentialsContainer]", "serviceWorker−[object ServiceWorkerContainer]",
		"keyboard−[object Keyboard]", "gpu−[object GPU]", "doNotTrack−null", "serial−[object Serial]",
		"pdfViewerEnabled−true", "language−" + powLocaleTag, "geolocation−[object Geolocation]",
		"userAgentData−[object NavigatorUAData]", "getUserMedia−function getUserMedia() { [native code] }",
		"sendBeacon−function sendBeacon() { [native code] }",
		fmt.Sprintf("hardwareConcurrency−%d", core),
		"windowControlsOverlay−[object WindowControlsOverlay]",
	}
	return keys
}

// powMaxAttempts 是上游 SDK 的 maxAttempts（class TYt 的 `5e5`）。
const powMaxAttempts = 500000

// powErrorPrefix 是上游求解失败时返回的哨兵前缀（buildGenerateFailMessage）。
const powErrorPrefix = "wQ8Lk5FbGpA2NcR9dShT6gYjU7VxZ4D"

// powGenerate 求解 sentinel proof-of-work。
//
// 算法是 FNV-1a 32 位加 avalanche finalizer，不是任何加密哈希——上游 SDK 里
// 它就是一段内联函数：
//
//	let e = 2166136261
//	for (...) e ^= t.charCodeAt(r), e = Math.imul(e, 16777619) >>> 0
//	e ^= e >>> 16; e = Math.imul(e, 2246822507) >>> 0
//	e ^= e >>> 13; e = Math.imul(e, 3266489909) >>> 0
//	e ^= e >>> 16
//
// 判据是**十六进制字符串**比较（`digest.substring(0, difficulty.length) <= difficulty`），
// 不是字节数组比较：difficulty 形如 "06533e"，含义是「摘要的十六进制前缀不超过它」。
// 摘要因此必须零填充到 8 位，否则位数不足时前缀比较会得到错误结果。
//
// 每次尝试改写 config 的两个槽位，这与 SDK 的 _getAnswer 完全一致：
//   - index 3 是计数器（requirements token 固定为 1，命中时是本次的 i）；
//   - index 9 是已耗时毫秒（SDK: Math.round(performance.now() - start)）。
func powGenerate(seed, difficulty string, config []any, limit int) (string, bool) {
	started := time.Now()
	target := strings.TrimSpace(difficulty)
	for i := 0; i < limit; i++ {
		if len(config) > 9 {
			config[3] = i
			config[9] = int(time.Since(started).Milliseconds())
		}
		encoded := base64.StdEncoding.EncodeToString(mustMarshal(config))
		if hexPrefixLE(fnv1a32(seed+encoded), target) {
			return encoded, true
		}
	}
	return powErrorPrefix + base64.StdEncoding.EncodeToString([]byte("null")), false
}

// fnv1a32 是上游 SDK 的摘要函数，返回零填充到 8 位的十六进制串。
func fnv1a32(text string) string {
	h := uint32(2166136261)
	for i := 0; i < len(text); i++ {
		h ^= uint32(text[i])
		h *= 16777619
	}
	h ^= h >> 16
	h *= 2246822507
	h ^= h >> 13
	h *= 3266489909
	h ^= h >> 16
	return fmt.Sprintf("%08x", h)
}

// hexPrefixLE 复现 JS 的 `digest.substring(0, n) <= target` 字符串比较。
// 空 difficulty 表示无难度要求，任何摘要都满足。
func hexPrefixLE(digest, target string) bool {
	if target == "" {
		return true
	}
	if len(target) > len(digest) {
		target = target[:len(digest)]
	}
	return digest[:len(target)] <= target
}

func mustMarshal(v any) []byte {
	data, _ := json.Marshal(v)
	return data
}

func randomChoice(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[rand.Intn(len(items))]
}
