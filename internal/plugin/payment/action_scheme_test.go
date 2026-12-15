package payment

import (
	"errors"
	"testing"
)

// TestActionQRCodeAcceptsChannelSchemes pins the compatibility contract: every
// scheme a channel actually hands out has to pass, otherwise a normal payment
// stops working. The values are the ones seen in the wild — 微信 native pay,
// 支付宝 App / 当面付, 银联, 财付通 — plus the http(s) payloads of the ordinary
// gateways.
func TestActionQRCodeAcceptsChannelSchemes(t *testing.T) {
	cases := []struct {
		target string
		link   bool // whether the payload may also be rendered as an <a href>
	}{
		{"https://qr.alipay.com/abc123", true},
		{"http://127.0.0.1:8080/qr/1", true},
		{"https://api.huifu.com/hostingh5/?jump_id=H1", true},
		{"weixin://wxpay/bizpayurl?pr=abc123", true},
		{"weixin://", true},
		{"wxpay://pay/1", true},
		{"alipays://platformapi/startApp?appId=20000067&url=https%3A%2F%2Fqr.alipay.com%2Fabc", true},
		{"alipays://", true},
		{"alipay://platformapi/startapp?saId=10000007", true},
		{"alipayqr://platformapi/startapp?saId=10000007&qrcode=https%3A%2F%2Fqr.alipay.com%2Fabc", true},
		{"uppay://uppayservice/?style=token&paydata=abc", true},
		{"unionpay://pay/1", true},
		{"tenpay://pay/1", true},
		{"mqqapi://forward/url?url_prefix=https%3A%2F%2Fqpay.qq.com", true},
		// A QR payload that is an inline image rather than a link (upstream's
		// wxpay_qrcode template handles the same prefix). It validates so the
		// channel keeps working, but it is never turned into an href.
		{"data:image/png;base64,iVBORw0KGgo=", false},
	}
	for _, testCase := range cases {
		action := Action{Type: ActionQRCode, URL: testCase.target}
		if err := action.Validate(); err != nil {
			t.Errorf("qrcode %q rejected: %v", testCase.target, err)
		}
		if got := action.SafeScheme(); got != testCase.link {
			t.Errorf("qrcode %q SafeScheme=%v want %v", testCase.target, got, testCase.link)
		}
	}
}

// TestActionQRCodeRejectsScriptSchemes is the fix for the payment page XSS:
// url.ParseRequestURI accepts "javascript:alert(1)" because a scheme without a
// host is a valid URI, and the scan page turns the payload into an <a href>.
func TestActionQRCodeRejectsScriptSchemes(t *testing.T) {
	for _, target := range []string{
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"javascript:fetch('/api/v1/admin/users')",
		"vbscript:msgbox(1)",
		"data:text/html,<script>alert(1)</script>",
		"data:text/javascript,alert(1)",
		"file:///etc/passwd",
		"relative/path",
		"http://",
		"",
	} {
		if err := (Action{Type: ActionQRCode, URL: target}).Validate(); !errors.Is(err, ErrInvalidAction) {
			t.Errorf("qrcode %q error=%v", target, err)
		}
	}
}

// TestActionURLSchemeRejectsScriptSchemes closes the same hole on the deep-link
// action: page.go follows it with a bare location assignment.
func TestActionURLSchemeRejectsScriptSchemes(t *testing.T) {
	for _, target := range []string{
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"",
	} {
		if err := (Action{Type: ActionURLScheme, URL: target}).Validate(); !errors.Is(err, ErrInvalidAction) {
			t.Errorf("urlscheme %q error=%v", target, err)
		}
	}
	for _, target := range []string{
		"weixin://wxpay/bizpayurl?pr=abc123",
		"alipays://platformapi/startApp?appId=20000067",
		"uppay://uppayservice/?style=token&paydata=abc",
		"https://scheme.example/enter?order=1",
	} {
		if err := (Action{Type: ActionURLScheme, URL: target}).Validate(); err != nil {
			t.Errorf("urlscheme %q rejected: %v", target, err)
		}
	}
}

// TestSafeURLSchemeGuardsThePageLayer covers the helper the scan page calls
// before it wraps a payload in template.URL, which skips html/template's url
// filter. A stored attempt payload never went through Validate, so it has to be
// judged here as well.
func TestSafeURLSchemeGuardsThePageLayer(t *testing.T) {
	rejected := []string{
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"relative/path",
	}
	for _, target := range rejected {
		if SafeURLScheme(target) {
			t.Errorf("SafeURLScheme(%q)=true want false", target)
		}
	}
	accepted := []string{
		"https://bank.example/pay/1",
		"weixin://wxpay/bizpayurl?pr=x",
		"alipays://platformapi/startApp?appId=20000067",
		// The scheme is safe; the payload still contains markup, which is why the
		// page layer escapes it separately.
		"https://x.example/</script><svg onload=alert(1)>",
	}
	for _, target := range accepted {
		if !SafeURLScheme(target) {
			t.Errorf("SafeURLScheme(%q)=false want true", target)
		}
	}
}
