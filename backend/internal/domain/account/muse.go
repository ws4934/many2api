package account

import "time"

const (
	MuseImageLimit     = "muse_image_limit"
	MuseVideoLimit     = "muse_video_limit"
	MuseVideoWeekLimit = "muse_video_7d_limit"
	MuseWeek           = 7 * 24 * time.Hour
	MuseWeekly         = "weekly_usage"
	MuseExtra          = "muse_extra_tokens"
	MuseImage          = "muse-image"
	MuseImage2         = "muse-image-2.0"
	MuseVideo          = "muse-video"
	MuseVideo2         = "muse-video-2.0"
)

// Muse reports weekly percentages and extra tokens, not prices per output.
func DebitsRequestUnits(mode string) bool {
	switch mode {
	case "", "weekly", MuseWeekly, MuseExtra:
		return false
	}
	return true
}

type MuseMediaUsage struct {
	Images24h     int64
	Videos24h     int64
	Videos7d      int64
	ImageCooldown *ModelQuotaBlock
	VideoCooldown *ModelQuotaBlock
}

func (u MuseMediaUsage) Count(model string) int64 {
	switch model {
	case MuseImage, MuseImage2:
		return u.Images24h
	case MuseVideo, MuseVideo2:
		return u.Videos7d
	}
	return 0
}

func (c *RoutingCandidate) UsingMuseExtra() bool {
	return c.QuotaWindow != nil && c.QuotaWindow.Mode == MuseExtra
}

// The exact reset is not exposed. Probe after the oldest successful
// delivery rolls off, with a buffer and bounded retry delay.
func MuseCooldown(now, oldest time.Time, previousFailures int, window time.Duration) time.Duration {
	base, ceiling := time.Hour, 6*time.Hour
	if window == MuseWeek {
		// A partially observed account can have older deliveries outside the
		// gateway. Without any local history, back off instead of assuming 7d.
		base, ceiling = 6*time.Hour, MuseWeek
	}
	delay := base
	if due := oldest.Add(window + 5*time.Minute); !oldest.IsZero() && due.After(now) {
		delay = due.Sub(now)
	}
	if previousFailures > 0 {
		delay = max(delay, base<<min(previousFailures, 3))
	}
	return min(ceiling, max(30*time.Minute, delay))
}
