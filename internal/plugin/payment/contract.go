package payment

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	ErrInvalidPlugin         = errors.New("invalid payment plugin")
	ErrDuplicatePlugin       = errors.New("duplicate payment plugin")
	ErrPluginNotFound        = errors.New("payment plugin not found")
	ErrUnsupportedCapability = errors.New("payment plugin capability is unsupported")
	ErrInvalidAction         = errors.New("invalid payment action")
	// ErrInvalidConfiguration marks a channel configuration that is missing a
	// field the plugin cannot work without.
	ErrInvalidConfiguration = errors.New("invalid channel configuration")
	// ErrCallbackRejected marks an asynchronous notification that failed
	// signature verification or carried an unusable payload.
	ErrCallbackRejected = errors.New("payment callback rejected")
)

type Capability string

const (
	CapabilityPayment  Capability = "payment"
	CapabilityQuery    Capability = "query"
	CapabilityClose    Capability = "close"
	CapabilityRefund   Capability = "refund"
	CapabilityTransfer Capability = "transfer"
)

type Metadata struct {
	Code         string
	Name         string
	Capabilities []Capability
}

type CreateRequest struct {
	TradeNo       string
	Amount        int64
	Currency      string
	Description   string
	PaymentType   string
	NotifyURL     string
	ReturnURL     string
	ClientIP      string
	Method        string
	Extra         map[string]string
	Configuration map[string]string
}

type Plugin interface {
	Metadata() Metadata
	CreatePayment(context.Context, CreateRequest) (Action, error)
}

// RefundRequest asks a channel to return money for an order it already captured.
// TradeNo is the channel's own reference for the original payment (req_seq_id at
// most acquirers), RefundNo the new reference for this refund.
type RefundRequest struct {
	TradeNo    string
	OrgTradeNo string
	RefundNo   string
	Amount     int64
	// OrgAmount is the original paid amount. Acquirers such as QQ Pay require it
	// next to the refund amount; the ones that do not simply ignore it.
	OrgAmount     int64
	Currency      string
	Description   string
	Configuration map[string]string
	Extra         map[string]string
}

// RefundResult carries the channel's refund reference, when it returns one.
type RefundResult struct {
	ChannelRefundNo string
	Amount          int64
}

// Refunder is implemented by plugins whose channel can actually send money back
// (CapabilityRefund). A plugin without it only supports a bookkeeping refund,
// which the finance layer records without telling the channel.
type Refunder interface {
	Refund(context.Context, RefundRequest) (RefundResult, error)
}

// ConfigValidator is implemented by plugins that can reject an incomplete
// channel configuration (for example a channel without a signing key) before an
// order or a callback is attempted. Registry.ValidateConfiguration is the entry
// point the channel administration can call when it saves a channel.
type ConfigValidator interface {
	ValidateConfiguration(config map[string]string) error
}

type ActionType string

const (
	ActionJump      ActionType = "jump"
	ActionHTML      ActionType = "html"
	ActionQRCode    ActionType = "qrcode"
	ActionURLScheme ActionType = "urlscheme"
	ActionJSAPI     ActionType = "jsapi"
	ActionApp       ActionType = "app"
	ActionScan      ActionType = "scan"
	ActionWXPlugin  ActionType = "wxplugin"
	ActionWXApp     ActionType = "wxapp"
)

type Action struct {
	Type ActionType
	URL  string
	Data any
}

// safeActionSchemes is the whitelist of URI schemes a payment action may carry.
// A QR payload is not always an http URL — WeChat Pay hands out
// weixin://wxpay/bizpayurl?pr=... and 支付宝 hands out alipays://… — so the
// wallet schemes have to stay allowed. The list is a whitelist rather than a
// blocklist because the payload ends up in an <a href>: the scan page passes it
// through template.URL, which skips html/template's url filter, so one scheme
// the pages do not expect (javascript:, data:text/html, vbscript:) is a script
// injection on the payment page itself.
var safeActionSchemes = map[string]bool{
	"http":  true,
	"https": true,
	// 微信原生支付 weixin://wxpay/bizpayurl?pr=…，以及部分通道拼的 wxpay://…
	"weixin": true,
	"wxpay":  true,
	// 支付宝 App / 当面付：alipays://platformapi/startApp?…、alipayqr://…
	"alipay":   true,
	"alipays":  true,
	"alipayqr": true,
	// 银联 / 云闪付：uppay://uppayservice/?style=token&paydata=…、unionpay://…
	"uppay":    true,
	"unionpay": true,
	// 财付通 / 手机 QQ：tenpay://…、mqqapi://forward/url?…
	"tenpay": true,
	"mqqapi": true,
}

// SchemeAllowed reports whether a URI scheme belongs to the payment whitelist.
// Schemes are case insensitive (net/url lower-cases them already), so the check
// normalises before comparing.
func SchemeAllowed(scheme string) bool {
	return safeActionSchemes[strings.ToLower(strings.TrimSpace(scheme))]
}

// SafeURLScheme reports whether rawURL is an absolute URI whose scheme the
// payment pages may render as a link or hand to a wallet app. Callers that put a
// channel payload into an href (the scan page does) check this first, so a value
// that predates the validation — a persisted payment_attempts row, for instance
// — cannot become a javascript: link.
func SafeURLScheme(rawURL string) bool {
	parsed, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return SchemeAllowed(parsed.Scheme)
}

// SafeScheme applies SafeURLScheme to the action URL.
func (action Action) SafeScheme() bool {
	return SafeURLScheme(action.URL)
}

// inlineImageQR reports whether a QR payload is an inline image
// (data:image/…). Some acquirers ship the code as a base64 image instead of a
// URL, and upstream's wxpay_qrcode template handles the same prefix. The scan
// page only prints such a payload as text and never turns it into a link, so it
// stays accepted here, while every other data: subtype — the actual script
// vector, data:text/html — is refused.
func inlineImageQR(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "data:image/")
}

func (action Action) Validate() error {
	switch action.Type {
	case ActionJump:
		parsed, err := url.ParseRequestURI(action.URL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return ErrInvalidAction
		}
	case ActionQRCode:
		// A QR payload is not always an http URL: WeChat Pay hands out
		// weixin://wxpay/bizpayurl?pr=... and other acquirers use their own
		// wallet schemes, so those are accepted. Anything outside the whitelist
		// is refused at the source, because the scan page renders the payload
		// as a link the buyer clicks.
		parsed, err := url.ParseRequestURI(action.URL)
		if err != nil || (!SchemeAllowed(parsed.Scheme) && !inlineImageQR(action.URL)) {
			return ErrInvalidAction
		}
		scheme := strings.ToLower(parsed.Scheme)
		if (scheme == "http" || scheme == "https") && parsed.Host == "" {
			return ErrInvalidAction
		}
	case ActionURLScheme:
		// A deep link is exactly what the wallet schemes are for; a script
		// scheme here would be followed by the browser on the payment page.
		parsed, err := url.ParseRequestURI(action.URL)
		if err != nil || !SchemeAllowed(parsed.Scheme) {
			return ErrInvalidAction
		}
	case ActionHTML:
		if action.Data == nil || action.Data == "" {
			return ErrInvalidAction
		}
	case ActionJSAPI, ActionApp, ActionScan, ActionWXPlugin, ActionWXApp:
		if action.Data == nil {
			return ErrInvalidAction
		}
	default:
		return ErrInvalidAction
	}
	return nil
}

// ConfigField describes one key of a plugin's channel configuration so the
// administration UI can render a form without hard-coded knowledge of the
// plugin. Secret fields are never echoed back by the API.
type ConfigField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Secret   bool   `json:"secret"`
}

// Field types understood by the administration UI.
const (
	ConfigFieldText     = "text"
	ConfigFieldPassword = "password"
	ConfigFieldURL      = "url"
	ConfigFieldTextarea = "textarea"
	ConfigFieldSelect   = "select"
)

// Configurable is the optional capability of a plugin that publishes the shape
// of its channel configuration. Plugins that predate it keep working untouched.
type Configurable interface {
	ConfigFields() []ConfigField
}

// CallbackResult is the normalized outcome of an upstream notification. Amount
// is expressed in the smallest currency unit (cents) like every other amount in
// the platform, so the handler can compare it with the stored order directly.
type CallbackResult struct {
	TradeNo        string
	ChannelTradeNo string
	Amount         int64
	Paid           bool
	Raw            map[string]string
	// Ack is the exact body the upstream expects to stop retrying. Empty means
	// the generic "success" acknowledgement. Gateways with a proprietary
	// acknowledgement (Huifu wants RECV_ORD_ID_<trade_no>) set it here.
	Ack string
}

// CronHook is the optional capability upstream ticks through cron.php's plugin
// branch: every registered plugin that implements it is called periodically by
// the caller's scheduler (GorixPay does not start a ticker itself).
type CronHook interface {
	Cron(ctx context.Context) error
}

// CallbackVerifier is implemented by plugins that can authenticate and decode
// asynchronous notifications. The handler hands over the untouched request so
// each plugin keeps using its own header or form conventions; the raw body is
// still readable because the handler rewinds it.
type CallbackVerifier interface {
	VerifyCallback(ctx context.Context, r *http.Request, config map[string]string) (CallbackResult, error)
}

func validMetadata(metadata Metadata) bool {
	if !regexp.MustCompile(`^[a-z][a-z0-9_-]{1,63}$`).MatchString(metadata.Code) || metadata.Name == "" || len(metadata.Capabilities) == 0 {
		return false
	}
	seen := make(map[Capability]bool, len(metadata.Capabilities))
	for _, capability := range metadata.Capabilities {
		switch capability {
		case CapabilityPayment, CapabilityQuery, CapabilityClose, CapabilityRefund, CapabilityTransfer:
		default:
			return false
		}
		if seen[capability] {
			return false
		}
		seen[capability] = true
	}
	return true
}
