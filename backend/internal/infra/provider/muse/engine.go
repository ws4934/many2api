package muse

import (
	"context"
	"errors"
	"fmt"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
)

// engine is the complete per-request Muse transport. Credential import and
// renewal use the same HTTP session service regardless of this selection.
type engine interface {
	// Chat sends one prompt in a new side chat and reports the reply as
	// Markdown snapshots while it renders; it returns the final Markdown.
	Chat(ctx context.Context, s session, turn chatTurn, onText func(markdown string) error) (string, error)
	// Generate asks the agent for one image or video and returns its bytes.
	Generate(ctx context.Context, s session, job mediaJob) (mediaFile, error)
	// Usage reads the account's weekly usage and optional extra tokens.
	Usage(ctx context.Context, s session) (usage, error)
}

// client binds one engine to its input and admission limits. It is copied
// once per request, before any download or waiting for an account.
type client struct {
	engine
	fetchRemote      RemoteFetcher
	fileLimit        int
	numberFiles      bool
	quotaConcurrency int
}

var (
	_ engine = (*browserEngine)(nil)
	_ engine = protocolEngine{}
)

const (
	chatTimeout  = 5 * time.Minute
	imageTimeout = 4 * time.Minute
	videoTimeout = 10 * time.Minute // browser mode: a page is held throughout
	// Muse can deliver a video over 20 minutes after announcing it. Waiting
	// needs only a socket, so the protocol follows the thread for longer.
	protocolVideoTimeout = 30 * time.Minute
	usageTimeout         = time.Minute
)

// timedOut reports the engine's own deadline as errTimeout; the caller's
// cancellation or deadline stays a context error.
func timedOut(parent context.Context, err error) error {
	if err != nil && errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
		return fmt.Errorf("%w: %v", errTimeout, err)
	}
	return err
}

// session is the account and route used by one request.
type session struct {
	lease     *infraegress.Lease
	AccountID uint64
	Cookies   []cookie
	// Each new page (including a retry) starts from the current active jar.
	Load func(context.Context, *session) error
	Save func(context.Context, []cookie) error
	// OpenProxy is called after obtaining a page slot. The returned release
	// closes the session's relay when that page finishes.
	OpenProxy func(context.Context) (server string, release func(), err error)
	// Identity is the desktop browser the account presents; zero keeps the
	// browser's own.
	Identity browserIdentity
	// Timezone is the IANA zone the page runs in; empty keeps the browser's.
	Timezone string
}

// cookie uses the Cookie-Editor export field names, so an exported file is a
// stored credential as is.
type cookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain,omitempty"`
	Path     string  `json:"path,omitempty"`
	Expires  float64 `json:"expirationDate,omitempty"` // unix seconds; 0 is a session cookie
	HostOnly bool    `json:"hostOnly,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"sameSite,omitempty"` // lax, strict, no_restriction or unspecified
}

// attachment is a file put into the composer before the prompt is sent.
type attachment struct {
	RequiresFileRef bool
	Name            string
	MIME            string
	Data            []byte
}

type chatTurn struct {
	Prompt string
	Inputs []attachment
	OnSent func()
}

type mediaKind string

const (
	mediaImage mediaKind = "image"
	mediaVideo mediaKind = "video"
	// Input-only kinds; generated results remain image or video.
	mediaAudio mediaKind = "audio"
	mediaAny   mediaKind = "file"
)

type mediaJob struct {
	// When set, archive a video while its page-local blob is still available.
	storeVideo videoSink
	OnTransfer func(received, total int64)
	Kind       mediaKind
	Prompt     string
	Inputs     []attachment
	// InputDigests identify uploaded originals even after a video job resumes.
	InputDigests []string
	// Thread resumes a job whose prompt was already sent: the engine opens
	// this thread path (/thread/<id>) and only waits for its result.
	Thread string
	// OnSent marks the first possibly accepted click, before the page
	// confirms delivery. Losing confirmation is not safe to replay.
	OnSent func()
	// OnThread receives the thread path once the prompt is sent, so a restart
	// can resume the job instead of sending it again.
	OnThread func(path string) error
	// BeforeRetry durably detaches a confirmed empty video turn before a new send.
	BeforeRetry func() error
	// retrying is true only for the second (last) turn in the same browser budget.
	retrying     bool
	echoObserved bool // An input was returned; never replay this turn.
	// OnProgress reports observed milestones, not an upstream render percentage:
	// 20 sent/resumed, 40 reply observed, 60 attachment appeared, 90 downloaded.
	OnProgress func(int)
}

func (j mediaJob) reportProgress(value int) {
	if j.OnProgress != nil {
		j.OnProgress(value)
	}
}

type mediaFile struct {
	// A streamed video has an asset ID instead of an in-memory payload.
	assetID string
	seconds int
	echo    bool
	Data    []byte
	MIME    string
	// Width and Height are 0 when the browser cannot decode the file; the
	// headless shell has no H.264, so videos always report 0.
	Width, Height int
}

type usage struct {
	ExtraTokens int
	ExtraKnown  bool
	Plan        string    // "Free plan"
	UsedPercent float64   // weekly limit used, 0–100
	ResetAt     time.Time // zero when the panel shows no reset date
}

// Engine errors. The adapter maps them to gateway statuses.
var (
	errBrowserUnavailable = errors.New("muse browser unavailable")  // CDP endpoint unreachable: request-scoped 503
	errBrowserBusy        = errors.New("muse browser pages busy")   // every page slot taken for too long: request-scoped 503
	errLoggedOut          = errors.New("muse session logged out")   // login page; verify via /api/session
	errQuotaExhausted     = errors.New("muse usage limit reached")  // 429 until the weekly reset
	errNotDelivered       = errors.New("muse prompt not delivered") // composer never accepted or sent the prompt: 502
	errPromptRejected     = errors.New("muse explicitly rejected submission")
	errTimeout            = errors.New("muse reply timed out") // no reply or result in time: 504
)

// textOnlyError means the agent answered in text where a file was expected,
// usually a refusal. It is the request's fault, not the account's.
type textOnlyError struct{ Text string }

func (e *textOnlyError) Error() string { return "muse replied without a file: " + e.Text }

// Config holds the runtime settings the adapter reads on every call.
type Config struct {
	UseBrowser           bool
	SubscriptionActionID string
	// BrowserURL is the DevTools HTTP endpoint of the shared headless Chrome;
	// empty means http://muse-browser:9222 (use browserURL()).
	BrowserURL string
	// MaxPages caps concurrent browser pages; 0 means 2.
	MaxPages int
}

// DefaultBrowserURL is the browser service of the bundled docker-compose.
const DefaultBrowserURL = "http://muse-browser:9222"

func (c Config) browserURL() string {
	if c.BrowserURL != "" {
		return c.BrowserURL
	}
	return DefaultBrowserURL
}

func (c Config) maxPages() int {
	return settingsdomain.NormalizeMuseMaxPages(c.MaxPages)
}
