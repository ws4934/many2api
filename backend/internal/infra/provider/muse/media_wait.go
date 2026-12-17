package muse

import (
	"context"
	"regexp"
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
	`\b(?:failed|cannot|can['’]t|could not|couldn['’]t|unable to)\b[^.\n]{0,60}\b(?:generate|generated|generating|create|created|creating|render|provide|video|image|help)\b|` +
	`\b(?:video|image|render|upload)\b[^.\n]{0,32}\bfailed\b`)

type mediaTextWait struct {
	text          string
	changed       time.Time
	sawAttachment bool
}

func (w *mediaTextWait) textOnly(st mediaState, now time.Time) bool {
	if st.Pending > 0 || st.Ready != nil {
		w.sawAttachment = true
	}
	if st.MD != w.text || st.Stop || st.Stuck || st.Pending > 0 {
		w.text, w.changed = st.MD, now
		return false
	}
	return w.text != "" && now.Sub(w.changed) >= mediaQuietPeriod &&
		(mediaFailureText.MatchString(w.text) || !mediaReport.MatchString(w.text))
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

// A daily video rejection is distinct from the account-wide weekly limit.
// Require an explicit exhaustion statement, not a reminder or reset notice.
var videoQuotaText = regexp.MustCompile(`(?i)(?:滚动\s*24\s*小时|视频|今日|今天|每日|每天|24\s*小时)[^。！？!?\n]{0,24}(?:额度|配额|限额|次数)[^。！？!?\n]{0,12}(?:已耗尽|仍在耗尽周期|已用完|已经用完|已用尽|达到上限|已满|不足)|` +
	`\b(?:rolling\s*24[ -]*h(?:our)?|daily|24[ -]*h(?:our)?|video)\s*(?:video\s*)?(?:quota|limit|allowance|credits?)\s+(?:is\s+)?(?:exhausted|reached|used\s*up|exceeded|depleted)\b`)

// Keep observing during backoff so a late attachment takes precedence over
// prose. Never replay a resumed, ambiguous or already retried turn.
func (w *mediaTextWait) failure(ctx context.Context, st mediaState, now time.Time, job mediaJob, reported bool) error {
	textOnly := w.textOnly(st, now)
	if job.Kind == mediaVideo && !w.sawAttachment && now.Sub(w.changed) >= mediaQuietPeriod && videoQuotaText.MatchString(st.MD) {
		return &videoQuotaError{}
	}
	if !textOnly {
		return nil
	}
	if !mediaOutage(st.MD) {
		return &textOnlyError{Text: truncateRunes(st.MD, 300)}
	}
	retry := job.Thread == "" && !job.retrying && !w.sawAttachment && (job.Kind == mediaImage || (reported && job.BeforeRetry != nil)) &&
		explicitNoOutput(st.MD) && hasRetryBudget(ctx)
	if retry && now.Sub(w.changed) < mediaQuietPeriod+mediaRetryDelay {
		return nil
	}
	return &mediaBusyError{retry: retry}
}
