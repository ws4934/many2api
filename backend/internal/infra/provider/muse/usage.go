package muse

import (
	"cmp"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Both transports receive the same subscription object. topupBalance is
// denominated in internal units, not tokens. Use the explicit remaining label.
type subscription struct {
	Usage struct {
		Used     *float64 `json:"percentUsed"`
		ResetsAt int64    `json:"resetsAt"`
	} `json:"usage"`
	Plan string `json:"usageRowLabel"`
	Tier struct {
		Name string `json:"name"`
	} `json:"tier"`
	Extra json.RawMessage `json:"topupRowValueLabel"`
	Error string          `json:"error"`
}

func (s subscription) read() (usage, bool) {
	if s.Usage.Used == nil || *s.Usage.Used < 0 || *s.Usage.Used > 100 {
		return usage{}, false
	}
	u := usage{Plan: cmp.Or(s.Plan, s.Tier.Name), UsedPercent: *s.Usage.Used}
	if s.Usage.ResetsAt > 0 {
		u.ResetAt = time.Unix(s.Usage.ResetsAt, 0).UTC()
	}
	var label string
	if json.Unmarshal(s.Extra, &label) == nil {
		u.ExtraTokens, u.ExtraKnown = remainingTokens(label)
	}
	return u, true
}

// Require a remaining balance, never a pack size, price or usage percentage.
var extraLeft = regexp.MustCompile(`(?i)(?:^|[\s(（+:：])([0-9][0-9,]*(?:\.[0-9]+)?)\s*([kmb万萬亿億]?)\s*(?:tokens?\s+(?:left|remaining)\b|(?:个|個)?(?:令牌|代币|代幣|符元|词元|詞元|tokens?)\s*(?:剩余|剩餘))`)
var extraRemaining = regexp.MustCompile(`(?i)(?:剩余|剩餘|还剩|還剩|remaining)\s*[:：]?\s*([0-9][0-9,]*(?:\.[0-9]+)?)\s*([kmb万萬亿億]?)\s*(?:个|個)?(?:令牌|代币|代幣|符元|词元|詞元|tokens?)`)

func extraBalance(text string) (int, bool) {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !usageExtra.MatchString(strings.TrimSpace(line)) {
			continue
		}
		section := strings.Join(lines[i:min(i+5, len(lines))], " ")
		return remainingTokens(section)
	}
	return 0, false
}

func remainingTokens(section string) (int, bool) {
	m := extraLeft.FindStringSubmatch(section)
	if m == nil {
		m = extraRemaining.FindStringSubmatch(section)
	}
	if m == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", ""), 64)
	switch strings.ToUpper(m[2]) {
	case "K":
		value *= 1e3
	case "M":
		value *= 1e6
	case "B":
		value *= 1e9
	case "万", "萬":
		value *= 1e4
	case "亿", "億":
		value *= 1e8
	}
	if err != nil || value < 0 || value > 9e15 {
		return 0, false
	}
	return int(value), true
}
