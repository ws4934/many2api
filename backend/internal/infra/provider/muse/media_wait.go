package muse

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// A delivery report is not a delivered file. Muse can finish its text well
// before the attachment is mounted, including after the Stop button vanishes.
var mediaReport = regexp.MustCompile(`(?i)\.(?:webp|png|jpe?g|mp4|webm|mov)\b|imagine_media|deliverable|artifact|verified\s+generated|` +
	`(?:视频|影片|短片|图片|图像)[^。！？!?\n]{0,40}(?:已(?:经)?(?:成功)?生成|生成(?:成功|好了|完毕|完成)|已(?:经)?完成|做好了|正在|处理中|加载)|` +
	`(?:已(?:经)?(?:成功)?生成|生成好了|生成完毕|已完成|做好了|正在生成|正在制作|正在渲染|等待附件|正在上传)|` +
	`(?:^|[。.!！\n])\s*我?已经?按照?[^，,。.!！？?；;\n]{1,48}(?:作为|用作)(?:第一帧|首帧)(?:参考图)?生成了?(?:视频)?\s*(?:[，,。.!！；;]|$)|` +
	`\b(?:video|clip|image|picture|animation)\b[^.\n]{0,60}\b(?:generated|created|rendered|completed|ready|processing|loading)\b|` +
	`\b(?:generating|creating|rendering|uploading|generated|created|rendered|completed)\b[^.\n]{0,32}\b(?:video|clip|image|picture|animation)\b`)

// Failure takes precedence over an earlier success claim in the same reply.
var mediaFailureText = regexp.MustCompile(`(?i)(?:未|没(?:有)?|无法|不能|未能)[^。！？!?\n]{0,16}(?:生成|制作|提供|完成)|` +
	`(?:生成|制作|渲染|处理|上传)[^。！？!?\n]{0,12}(?:失败|未成功)|` +
	`\b(?:not|never|hasn['’]t|wasn['’]t|isn['’]t)\s+(?:(?:be|been|successfully)\s+){0,3}(?:generated|created|completed|ready)|` +
	`\b(?:no|without)\s+(?:video|clip|image|picture|animation)\b[^.\n]{0,60}\b(?:generated|created|ready)|` +
	`(?:做|生成|制作)不(?:了|出来|成)|\b(?:failed|cannot|can['’]t|could not|couldn['’]t|unable to)\b[^.\n]{0,60}\b(?:generate|generated|generating|create|created|creating|render|provide|make|video|clip|image|help)\b|` +
	`\b(?:video|clip|image|render|upload)\b[^.\n]{0,32}\bfailed\b`)

// Muse can acknowledge a brief long before the first attachment is mounted.
var mediaStarted = regexp.MustCompile(`(?i)(?:^|[.!\n])\s*(?:i(?:['’]m| am)\s+)?(?:making|generating|creating|rendering)\s+` +
	`[^.!?\n]{0,80}\b(?:clip|video|animation)\b(?:\s+(?:right\s+)?now)?\s*(?:[.!…,。！—]|$)|` +
	`已开始使用内置视频通道生成|(?:^|[。！!\n])\s*(?:我)?(?:已(?:经)?)?按(?:照)?[^。！？!?\n]{0,64}(?:纯文本|純文字|brief)[^。！？!?\n]{0,30}(?:全新|重新)?生成(?:启动|啟動|中|[：:])`)

// The brief is often repeated after the verb: "Got it — animating that figure
// from your still, 6 seconds". Capture the clause up to its first separator.
var mediaAnnounced = regexp.MustCompile(`(?i)(?:^|[.!\n])\s*(?:(?:got it|sure(?: thing)?|okay|ok|on it|alright|absolutely|of course|perfect|great)\s*[,.!:—–-]+\s*)?` +
	`(?:i(?:['’]m| am)\s+)?(?:now\s+)?(making|generating|creating|rendering|producing|animating)\s+((?:your|the|an?|this|that|it)\b[^.!?,;—–\n]{0,120})`)
var announcedVideo = regexp.MustCompile(`(?i)\b(?:clip|video|animation)\b\s*(?:$|(?:now|right now|from|of|with|for|using|based|in|at|where|that|starting)\b)`)

// "Making a video of real people is not possible" describes, not reports.
var announcedStatement = regexp.MustCompile(`(?i)\b(?:is|isn|are|aren|was|wasn|would|wouldn|can|could|may|might|requires?|needs?|takes?|violates?|goes)\b`)

// "On it — 10 seconds, 9:16 portrait" accepts the brief without naming it.
var mediaAccepted = regexp.MustCompile(`(?i)^\s*(?:on it|got it|will do|好的|收到|没问题|马上)\s*(?:[,.!，。！:：—–-]|$)`)

func mediaAnnouncement(text string) bool {
	if mediaAccepted.MatchString(text) {
		return true
	}
	for _, m := range mediaAnnounced.FindAllStringSubmatch(text, -1) {
		clause := strings.TrimSpace(m[2])
		if !announcedStatement.MatchString(clause) && (strings.EqualFold(m[1], "animating") || announcedVideo.MatchString(clause)) {
			return true
		}
	}
	return false
}

var mediaQuestion = regexp.MustCompile(`[?？]|请(?:你)?(?:确认|提供)|是否|需要你|拒绝|不支持`)

func mediaInProgress(text string) bool {
	return (mediaStarted.MatchString(text) || mediaAnnouncement(text)) && !mediaQuestion.MatchString(text) && !mediaFailureText.MatchString(text)
}

type mediaTextWait struct {
	text          string
	changed       time.Time
	sawAttachment bool
}

func (w *mediaTextWait) textOnly(st mediaState, now time.Time) bool {
	attachment := st.Pending > 0 || st.Ready != nil || st.Poster != ""
	if attachment {
		w.sawAttachment = true
	}
	if st.MD != w.text || st.Stop || st.Stuck || attachment {
		w.text, w.changed = st.MD, now
		return false
	}
	return w.text != "" && now.Sub(w.changed) >= mediaQuietPeriod &&
		(mediaFailureText.MatchString(w.text) || !mediaReport.MatchString(w.text) && !mediaInProgress(w.text))
}

const (
	mediaQuietPeriod = 15 * time.Second
	mediaRetryDelay  = 20 * time.Second
)

// mediaBusyError is a completed text reply, never a transport failure.
type mediaBusyError struct{ retry bool }

func (*mediaBusyError) Error() string { return "muse media service busy" }

func hasRetryBudget(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && ok && time.Until(deadline) >= 3*time.Minute
}

// A number or "try again" alone is not evidence of a media outage.
var outageText = regexp.MustCompile(`(?i)(?:服务|接口|后端|服务器|那边)[^。！？!?\n]{0,24}(?:过载|超载|繁忙|拥挤|暂时?不可用|暂时无法使用|返回了错误|\b50[234]\b)|` +
	`\b(?:service|server|backend)\b[^.\n]{0,40}\b(?:overloaded|busy|temporarily unavailable|unavailable|down|50[234])\b|\bHTTP\s*50[234]\b|\b50[234]\s+service unavailable\b`)
var nonTransient = regexp.MustCompile(`(?i)国家|地区|违规|政策|安全|审核|不允许|额度|积分|上限|\b(?:country|region|policy|policies|safety|moderation|not allowed|credits?|quota|limit reached)\b`)
var noOutput = regexp.MustCompile(`(?i)(?:未能|无法|没有|没能|没|未)(?:成功)?(?:生成|产出|创建|制作)|(?:生成|制作|渲染)(?:视频|图片)?失败|\b(?:failed to|could not|couldn['’]t|unable to) (?:generate|create|render)\b|\b(?:no (?:image|video|file) (?:was )?(?:generated|created|produced)|not (?:generated|created))\b`)
var possibleOutput = regexp.MustCompile(`(?i)上传|下载|交付|附件|已生成|正在|尚未|还没|重试中|\b(?:upload|download|delivery|attachment|processing|retrying|yet|pending|still)\b`)

func mediaOutage(text string) bool {
	return outageText.MatchString(text) && !nonTransient.MatchString(text)
}
func explicitNoOutput(text string) bool {
	return noOutput.MatchString(text) && !possibleOutput.MatchString(text) && !mediaReport.MatchString(noOutput.ReplaceAllString(text, ""))
}

// Match the product as well as the rejection. A weekly notice or a
// description of a future reset is not a product-specific denial.
const (
	quotaSpentZH = `(?:额度|額度|配额|配額|限额|限額|次数|次數|上限)\s*(?:已经|已經|仍在|已|均已)?\s*(?:耗尽|耗盡|用完|用尽|用盡|达(?:到)?上限|達(?:到)?上限|满|滿|不足)`
	videoWeek    = `(?:近|过去|過去|最近|滚动|滾動)?\s*[7七]\s*(?:天|日)|(?:每周|每週|本周|本週)|\b(?:7[ -]?days?|weekly)\b`
)

func mediaQuotaPattern(zh, en string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:` + zh + `)(?:生成|制作|製作|通道)?的?\s*(?:(?:` + videoWeek + `|每日|今天|今日|使用|可用|(?:滚动|滾動)?\s*24\s*(?:小时|小時))\s*)?` + quotaSpentZH + `|` +
		`(?:已达(?:到)?|已達(?:到)?)(?:今日|每天|每日|近\s*7\s*天)?(?:` + zh + `)(?:生成)?(?:次数|次數)?(?:上限|限额|限額)|` +
		`\b(?:` + en + `)s?\s+(?:generation\s+)?(?:quota|limit|allowance|credits?)\s+(?:(?:is|has been)\s+)?(?:exhausted|reached|used\s*up|exceeded|depleted)\b|` +
		`(?:` + zh + `)(?:生成)?上限已(?:达到|達到)|` +
		`\b(?:reached|hit|exceeded|used up) (?:your |the )?(?:daily |weekly |rolling 24h |7-day )?(?:` + en + `)s? (?:generation )?(?:quota|limit|allowance|credits?)\b`)
}

var videoQuotaText = mediaQuotaPattern("视频|視頻|影片", "video")
var imageQuotaText = mediaQuotaPattern("图片|圖片|图像|圖像|绘图|繪圖|生图", "image|picture")
var dayWindow = regexp.MustCompile(`(?i)24\s*(?:小时|小時|h)|每日|\bdaily\b`)
var weekWindow = regexp.MustCompile(`(?i)` + videoWeek)
var rollingDenial = regexp.MustCompile(`(?i)(?:(?:近|过去|過去|最近|滚动|滾動)\s*[7七]\s*(?:天|日)|(?:滚动|滾動)\s*24\s*(?:小时|小時))\s*` + quotaSpentZH + `|\b(?:rolling |past |last )?7[ -]?day(?:s)? (?:quota|limit) (?:is )?(?:exhausted|reached|exceeded)\b`)
var otherQuota = regexp.MustCompile(`(?i)图片|圖片|图像|圖像|账户|账号|令牌|\b(?:image|account|token)s?\b`)
var quotaRecovered = regexp.MustCompile(`(?i)如果|假如|若已|未达到|未達到|\bif you\b|已恢复|已恢復|已重置|\b(?:has been reset|is available again)\b`)

// Some video denials are surfaced as 403 rather than 429. Require a
// scoped denial in the reply; HTTP status alone says nothing about quota.
func mediaLimitError(kind mediaKind, text string, safe bool) error {
	if text == "" || quotaRecovered.MatchString(text) {
		return nil
	}
	switch kind {
	case mediaVideo:
		if videoQuotaText.MatchString(text) || (!otherQuota.MatchString(text) && rollingDenial.MatchString(text)) {
			return &videoQuotaError{safe: safe, weekly: weekWindow.MatchString(text) && !dayWindow.MatchString(text)}
		}
	case mediaImage:
		if imageQuotaText.MatchString(text) {
			return &imageQuotaError{safe: safe}
		}
	}
	return nil
}

// Only replay a self-contained denial of both output and charge. Qualifiers,
// retry promises, earlier progress and uncertain delivery must not pass.
var replayAmbiguous = regexp.MustCompile(`(?i)自动|自動|已启动|排队|等待|稍后|恢复|如果|假如|已经生成|之前|此前|\b(?:if|previously|queued|automatically|later|will|when)\b`)
var noCharge = regexp.MustCompile(`(?i)^(?:[^。！？!?\n]{1,64}(?:已用完|已耗尽|已達上限|已达上限)[，。； ]+(?:未|没有)生成(?:视频|图片|图像)?[，。； ]+(?:未|没有)扣(?:费|除(?:额度|积分))。?|[^.!?\n]{1,80}(?:reached|exhausted|exceeded)[.,; ]+no (?:video|image) was generated[.,; ]+(?:and )?no credits were charged\.?)\s*$`)

// Keep observing during backoff so a late attachment takes precedence over
// prose. Never replay a resumed, ambiguous or already retried turn.
func (w *mediaTextWait) failure(ctx context.Context, st mediaState, now time.Time, job mediaJob, reported bool) error {
	textOnly := w.textOnly(st, now)
	if !w.sawAttachment && now.Sub(w.changed) >= mediaQuietPeriod {
		safe := job.Thread == "" && !job.retrying && !job.echoObserved && noCharge.MatchString(st.MD) && !possibleOutput.MatchString(st.MD) && !replayAmbiguous.MatchString(st.MD)
		if err := mediaLimitError(job.Kind, st.MD, safe); err != nil {
			return err
		}
	}
	if !textOnly {
		return nil
	}
	if !mediaOutage(st.MD) {
		return &textOnlyError{Text: truncateRunes(st.MD, 300)}
	}
	retry := job.Thread == "" && !job.retrying && !job.echoObserved && !w.sawAttachment && (job.Kind == mediaImage || (reported && job.BeforeRetry != nil)) &&
		explicitNoOutput(st.MD) && hasRetryBudget(ctx)
	if retry && now.Sub(w.changed) < mediaQuietPeriod+mediaRetryDelay {
		return nil
	}
	return &mediaBusyError{retry: retry}
}
