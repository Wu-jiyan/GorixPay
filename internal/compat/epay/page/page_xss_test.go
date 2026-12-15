package page

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gorixpay/internal/payment/model"
	pluginpayment "gorixpay/internal/plugin/payment"
)

// mobileAgent is a plain phone browser: it gets the wxpay_wap / alipay_h5
// layouts, which are the ones that render the primary button.
const mobileAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Mobile/15E148"

// TestScanPageDropsNonWhitelistedHref is the regression test for the scan page
// XSS: a channel payload of "javascript:..." used to be wrapped in template.URL,
// which skips html/template's url filter, and rendered as <a href="javascript:…">.
// The action may still come back from a stored attempt (which never re-validates),
// so the page itself has to refuse the scheme.
func TestScanPageDropsNonWhitelistedHref(t *testing.T) {
	for index, payload := range []string{
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
	} {
		starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionQRCode, URL: payload}}
		router, db := newPageRouter(t, WithStarter(starter))
		tradeNo := fmt.Sprintf("T-XSS-%d", index)
		order := model.Order{ID: "order-xss-" + tradeNo, TradeNo: tradeNo, OutTradeNo: "OUT-" + tradeNo, Status: model.StatusPending,
			Name: "测试商品", Amount: 100, PaymentType: "bank"}
		if err := db.Create(&order).Error; err != nil {
			t.Fatal(err)
		}
		recorder := callPageWithUserAgent(t, router, "/pay/bank/"+tradeNo+"/", mobileAgent)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status=%d", payload, recorder.Code)
		}
		body := recorder.Body.String()
		for _, banned := range []string{"href=\"javascript", "href=javascript", "href=\"data:", "href=JavaScript"} {
			if strings.Contains(body, banned) {
				t.Fatalf("%q leaked a script href %q: %s", payload, banned, body)
			}
		}
		// The buyer still gets a way to pay: the copy-the-link recipe replaces the
		// button that had to be dropped.
		if !strings.Contains(body, "请复制下方链接，在对应的 App 里打开。") {
			t.Fatalf("%q: missing the copy-the-link hint: %s", payload, body)
		}
		if strings.Contains(body, ">打开支付页<") {
			t.Fatalf("%q: the primary button should not render without a safe href: %s", payload, body)
		}
	}
}

// TestScanPageKeepsWhitelistedHref keeps the button working for the payloads a
// channel really returns: http(s) pages and wallet deep links.
func TestScanPageKeepsWhitelistedHref(t *testing.T) {
	for index, payload := range []string{
		"https://bank.example/qr/1",
		"weixin://wxpay/bizpayurl?pr=abc",
		"alipays://platformapi/startApp?appId=20000067",
	} {
		starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionQRCode, URL: payload}}
		router, db := newPageRouter(t, WithStarter(starter))
		tradeNo := fmt.Sprintf("T-OK-%d", index)
		order := model.Order{ID: "order-ok-" + tradeNo, TradeNo: tradeNo, OutTradeNo: "OUT-" + tradeNo, Status: model.StatusPending,
			Name: "测试商品", Amount: 100, PaymentType: "bank"}
		if err := db.Create(&order).Error; err != nil {
			t.Fatal(err)
		}
		body := callPageWithUserAgent(t, router, "/pay/bank/"+tradeNo+"/", mobileAgent).Body.String()
		if !strings.Contains(body, `href="`+payload+`"`) {
			t.Fatalf("%q lost its href: %s", payload, body)
		}
		if !strings.Contains(body, ">打开支付页<") {
			t.Fatalf("%q lost the primary button: %s", payload, body)
		}
	}
}

// TestURLSchemePageEscapesScriptBreak pins the second half of the fix: the
// urlscheme bridge page used to interpolate the target with %q, which quotes the
// value but leaves <, > and / alone, so a URL carrying </script> closed the
// script block and the rest of the payload ran as markup.
func TestURLSchemePageEscapesScriptBreak(t *testing.T) {
	payload := "https://x.example/</script><svg onload=alert(1)>"
	starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionURLScheme, URL: payload}}
	router, db := newPageRouter(t, WithStarter(starter))
	order := model.Order{ID: "order-scheme", TradeNo: "T-SCHEME", OutTradeNo: "OUT-SCHEME", Status: model.StatusPending,
		Name: "测试商品", Amount: 100, PaymentType: "bank"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	recorder := callPageWithUserAgent(t, router, "/pay/bank/T-SCHEME/", mobileAgent)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d", recorder.Code)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "location.href=") {
		t.Fatalf("the deep link is gone: %s", body)
	}
	for _, banned := range []string{"</script><svg", "</script><svg onload", "<svg onload"} {
		if strings.Contains(body, banned) {
			t.Fatalf("payload escaped the script block via %q: %s", banned, body)
		}
	}
	// html/template renders the value as a JS string literal and escapes < > &.
	if !strings.Contains(body, `\u003c/script\u003e`) {
		t.Fatalf("payload was not JS-escaped: %s", body)
	}
}

// TestURLSchemePageKeepsTheRedirectWorking makes sure the escaping change did not
// trade a hole for a broken redirect: the everyday target has to come out as a
// single, valid JS string argument.
func TestURLSchemePageKeepsTheRedirectWorking(t *testing.T) {
	target := "https://bank.example/pay/1?order=T1&sign=abc"
	starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionURLScheme, URL: target}}
	router, db := newPageRouter(t, WithStarter(starter))
	order := model.Order{ID: "order-scheme-ok", TradeNo: "T-SCHEME-OK", OutTradeNo: "OUT-SCHEME-OK",
		Status: model.StatusPending, Name: "测试商品", Amount: 100, PaymentType: "bank"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	body := callPageWithUserAgent(t, router, "/pay/bank/T-SCHEME-OK/", mobileAgent).Body.String()
	// & is escaped as \u0026, which JS reads back as & — the URL survives intact.
	if !strings.Contains(body, `location.href="https://bank.example/pay/1?order=T1\u0026sign=abc";`) {
		t.Fatalf("redirect target was mangled: %s", body)
	}
}

// TestURLSchemePageRefusesScriptScheme covers the stored-attempt replay: the
// bridge page follows the target with a bare location assignment, so a persisted
// payload that never went through Validate must not be handed to the browser.
// The buyer is sent to the cashier instead of getting a script run on the
// payment page's own origin.
func TestURLSchemePageRefusesScriptScheme(t *testing.T) {
	starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionURLScheme, URL: "javascript:alert(1)"}}
	router, db := newPageRouter(t, WithStarter(starter))
	order := model.Order{ID: "order-scheme-bad", TradeNo: "T-SCHEME-BAD", OutTradeNo: "OUT-SCHEME-BAD",
		Status: model.StatusPending, Name: "测试商品", Amount: 100, PaymentType: "bank"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	recorder := callPageWithUserAgent(t, router, "/pay/bank/T-SCHEME-BAD/", mobileAgent)
	if recorder.Code != http.StatusFound || recorder.Header().Get("Location") != "https://pay.example/cashier.php?trade_no=T-SCHEME-BAD" {
		t.Fatalf("status=%d location=%q body=%s", recorder.Code, recorder.Header().Get("Location"), recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "alert(1)") {
		t.Fatalf("the script payload reached the page: %s", recorder.Body.String())
	}
}

// TestJumpPageQuotesTargetOnce is the double-escaping regression: the template
// used to run the target through printf "%q" and then let html/template quote the
// already-quoted text again, which produced a JS string whose value carried
// literal quote characters and pointed nowhere.
func TestJumpPageQuotesTargetOnce(t *testing.T) {
	starter := &stubStarter{action: pluginpayment.Action{Type: pluginpayment.ActionJump, URL: "https://bank.example/pay/1"}}
	router, db := newPageRouter(t, WithStarter(starter))
	order := model.Order{ID: "order-jump", TradeNo: "T-JUMP", OutTradeNo: "OUT-JUMP", Status: model.StatusPending,
		Name: "银行卡订单", Amount: 2000, PaymentType: "bank"}
	if err := db.Create(&order).Error; err != nil {
		t.Fatal(err)
	}
	body := callPageWithUserAgent(t, router, "/pay/bank/T-JUMP/", mobileAgent).Body.String()
	if !strings.Contains(body, `window.location.replace("https://bank.example/pay/1")`) {
		t.Fatalf("the redirect target is double-escaped: %s", body)
	}
	if strings.Contains(body, `\"https`) {
		t.Fatalf("inner quotes leaked into the JS string: %s", body)
	}
}
