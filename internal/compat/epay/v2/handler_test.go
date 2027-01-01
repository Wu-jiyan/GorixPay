package v2

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	channelrouter "gorixpay/internal/channel/router"
	"gorixpay/internal/compat/epay/signing"
	financemodel "gorixpay/internal/finance/model"
	financeservice "gorixpay/internal/finance/service"
	identitymodel "gorixpay/internal/identity/model"
	ledgermodel "gorixpay/internal/ledger/model"
	ledgerservice "gorixpay/internal/ledger/service"
	"gorixpay/internal/merchant/credential"
	paymentmodel "gorixpay/internal/payment/model"
	paymentorchestrator "gorixpay/internal/payment/orchestrator"
	paymentservice "gorixpay/internal/payment/service"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"
	"gorixpay/internal/platform/secret"
	pluginpayment "gorixpay/internal/plugin/payment"
	"gorixpay/internal/transfer"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type stubStarter struct {
	result paymentorchestrator.Result
	err    error
}

func (starter stubStarter) Start(context.Context, string) (paymentorchestrator.Result, error) {
	return starter.result, starter.err
}

type testEnv struct {
	t           *testing.T
	router      *gin.Engine
	db          *gorm.DB
	credentials *credential.Service
	orders      *paymentservice.Service
	finance     *financeservice.Service
	transfers   *transfer.Service
	merchant    identitymodel.Merchant
	privateKey  *rsa.PrivateKey
	platformPEM string
	cipher      *secret.Cipher
	now         time.Time
}

func newTestEnv(t *testing.T, name string, starter PaymentStarter) *testEnv {
	t.Helper()
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: "file:" + name + "?mode=memory&cache=shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(
		&identitymodel.Merchant{}, &identitymodel.MerchantCredential{}, &paymentmodel.Order{},
		&paymentmodel.Attempt{},
		&financemodel.Refund{}, &ledgermodel.Account{}, &ledgermodel.Balance{}, &ledgermodel.Transaction{},
		&ledgermodel.Entry{}, &ledgermodel.Freeze{}, &transfer.Order{}, &RequestNonce{}, &PlatformSetting{},
	); err != nil {
		t.Fatal(err)
	}
	uid := int64(1001)
	merchant := identitymodel.Merchant{ID: "merchant-1", LegacyUID: &uid, DisplayName: "merchant", Status: identitymodel.StatusActive}
	if err := db.Create(&merchant).Error; err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.NewCipher(bytes.Repeat([]byte{0x51}, 32), "v1")
	if err != nil {
		t.Fatal(err)
	}
	credentials := credential.NewService(db, cipher, time.Now)
	if _, _, err := credentials.CreateMD5(context.Background(), merchant.ID); err != nil {
		t.Fatal(err)
	}
	_, privatePEM, err := credentials.CreateRSA(context.Background(), merchant.ID)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := signing.ParseRSAPrivateKeyPEM(privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	ledger := ledgerservice.New(db, time.Now)
	now := time.Now().UTC()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	if err := Register(router, Deps{
		DB:          db,
		Credentials: credentials,
		Orders:      paymentservice.New(db, func() time.Time { return now }),
		Finance:     financeservice.New(db, ledger, func() time.Time { return now }),
		Transfers:   transfer.New(db, ledger, func() time.Time { return now }),
		Starter:     starter,
		SiteURL:     "https://pay.example",
		Cipher:      cipher,
	}); err != nil {
		t.Fatal(err)
	}
	signer, err := LoadSigner(context.Background(), db, cipher)
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{
		t: t, router: router, db: db, credentials: credentials,
		orders:    paymentservice.New(db, func() time.Time { return now }),
		finance:   financeservice.New(db, ledger, func() time.Time { return now }),
		transfers: transfer.New(db, ledger, func() time.Time { return now }),
		merchant:  merchant, privateKey: privateKey, platformPEM: signer.PublicKeyPEM(), cipher: cipher, now: now,
	}
}

func (env *testEnv) signedForm(values map[string]string) url.Values {
	env.t.Helper()
	values["pid"] = "1001"
	if _, ok := values["timestamp"]; !ok {
		values["timestamp"] = strconv.FormatInt(env.now.Unix(), 10)
	}
	values["sign_type"] = "RSA"
	signature, err := SignValuesRSA(values, env.privateKey)
	if err != nil {
		env.t.Fatal(err)
	}
	values["sign"] = signature
	form := url.Values{}
	for name, value := range values {
		form.Set(name, value)
	}
	return form
}

func (env *testEnv) post(path string, form url.Values) *httptest.ResponseRecorder {
	env.t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	env.router.ServeHTTP(response, request)
	return response
}

func (env *testEnv) decode(response *httptest.ResponseRecorder) map[string]any {
	env.t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		env.t.Fatalf("decode %s: %v", response.Body.String(), err)
	}
	return payload
}

func (env *testEnv) createOrder(outTradeNo string, amount int64, status paymentmodel.Status) paymentmodel.Order {
	env.t.Helper()
	order, _, err := env.orders.Create(context.Background(), paymentservice.CreateCommand{
		MerchantID: env.merchant.ID, OutTradeNo: outTradeNo, PaymentType: "alipay", Name: "test order",
		Amount: amount, NotifyURL: "https://merchant.example/notify", ClientIP: "127.0.0.1",
	})
	if err != nil {
		env.t.Fatal(err)
	}
	if status != paymentmodel.StatusPending {
		paidAt := env.now
		updates := map[string]any{"status": status, "updated_at": env.now}
		if status == paymentmodel.StatusPaid {
			updates["paid_at"] = paidAt
		}
		if err := env.db.Model(&paymentmodel.Order{}).Where("id = ?", order.ID).Updates(updates).Error; err != nil {
			env.t.Fatal(err)
		}
		order.Status = status
		order.PaidAt = &paidAt
	}
	return order
}

func TestPayQueryReturnsVerifiableSignedResponse(t *testing.T) {
	env := newTestEnv(t, "v2-query-success", nil)
	order := env.createOrder("ORDER-QUERY", 100, paymentmodel.StatusPaid)
	response := env.post("/api/pay/query", env.signedForm(map[string]string{"trade_no": order.TradeNo}))
	if response.Code != http.StatusOK {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	payload := verifySignedResponse(t, response.Body.Bytes(), env.platformPEM)
	if payload["code"] != float64(0) {
		t.Fatalf("code: %v", payload["code"])
	}
	if payload["money"] != "1.00" || payload["status"] != float64(1) || payload["type"] != "alipay" || payload["pid"] != "1001" {
		t.Fatalf("payload: %v", payload)
	}
	if payload["sign_type"] != "RSA" || payload["timestamp"] == "" || payload["sign"] == "" {
		t.Fatalf("envelope: %v", payload)
	}
}

func TestPayQueryRejectsMissingOrStaleTimestamp(t *testing.T) {
	env := newTestEnv(t, "v2-query-timestamp", nil)
	order := env.createOrder("ORDER-TS", 100, paymentmodel.StatusPending)

	missing := env.signedForm(map[string]string{"trade_no": order.TradeNo})
	missing.Del("timestamp")
	payload := env.decode(env.post("/api/pay/query", missing))
	if payload["code"] != float64(-3) || !strings.Contains(payload["msg"].(string), "时间戳") {
		t.Fatalf("missing timestamp: %v", payload)
	}

	stale := env.signedForm(map[string]string{"trade_no": order.TradeNo, "timestamp": strconv.FormatInt(env.now.Add(-400*time.Second).Unix(), 10)})
	payload = env.decode(env.post("/api/pay/query", stale))
	if payload["code"] != float64(-3) || !strings.Contains(payload["msg"].(string), "时间戳") {
		t.Fatalf("stale timestamp: %v", payload)
	}
}

func TestPayQueryRejectsTamperedParameters(t *testing.T) {
	env := newTestEnv(t, "v2-query-tamper", nil)
	order := env.createOrder("ORDER-TAMPER", 100, paymentmodel.StatusPending)

	tampered := env.signedForm(map[string]string{"trade_no": order.TradeNo})
	tampered.Set("trade_no", order.TradeNo+"9")
	payload := env.decode(env.post("/api/pay/query", tampered))
	if payload["code"] != float64(-3) || !strings.Contains(payload["msg"].(string), "签名") {
		t.Fatalf("tampered trade_no: %v", payload)
	}

	wrongSignature := env.signedForm(map[string]string{"trade_no": order.TradeNo})
	wrongSignature.Set("sign", "not-a-signature")
	payload = env.decode(env.post("/api/pay/query", wrongSignature))
	if payload["code"] != float64(-3) {
		t.Fatalf("wrong signature: %v", payload)
	}

	passwordless := env.signedForm(map[string]string{"trade_no": order.TradeNo})
	passwordless.Set("sign_type", "MD5")
	payload = env.decode(env.post("/api/pay/query", passwordless))
	if payload["code"] != float64(-3) {
		t.Fatalf("md5 sign type: %v", payload)
	}
}

func TestPaySubmitRejectsInvalidAmounts(t *testing.T) {
	env := newTestEnv(t, "v2-submit-amount", nil)
	for _, money := range []string{"0", "0.00", "-1", "0.001", "100000.01", "1e3"} {
		form := env.signedForm(map[string]string{
			"out_trade_no": "ORDER-AMOUNT-" + money, "notify_url": "https://merchant.example/notify",
			"name": "test", "money": money,
		})
		payload := env.decode(env.post("/api/pay/submit", form))
		if payload["code"] != float64(-1) {
			t.Fatalf("money %q accepted: %v", money, payload)
		}
	}
}

func TestPaySubmitRedirectsToCashier(t *testing.T) {
	env := newTestEnv(t, "v2-submit-redirect", nil)
	form := env.signedForm(map[string]string{
		"out_trade_no": "ORDER-SUBMIT", "notify_url": "https://merchant.example/notify",
		"name": "test", "money": "1.00",
	})
	response := env.post("/api/pay/submit", form)
	if response.Code != http.StatusFound {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	location := response.Header().Get("Location")
	if !strings.HasPrefix(location, "https://pay.example/cashier.php?trade_no=") {
		t.Fatalf("location: %q", location)
	}
}

func TestPaySubmitAcceptsBareCallbackHost(t *testing.T) {
	// 商户走 RSA 的 /api/pay/submit，把公网 IP 填成裸地址或裸地址带路径。
	// 之前这种写法会被 URLGuard 当成"内网"拒绝，原因是裸主机不是 URL。
	for index, bare := range []string{
		"189.105.117.47",
		"189.105.117.47/notify",
		"https://189.105.117.47",
	} {
		env := newTestEnv(t, "v2-submit-bare-"+strconv.Itoa(index), nil)
		form := env.signedForm(map[string]string{
			"out_trade_no": "ORDER-BARE-" + strconv.Itoa(index), "notify_url": bare,
			"return_url": bare, "name": "test", "money": "1.00",
		})
		response := env.post("/api/pay/submit", form)
		if response.Code != http.StatusFound {
			t.Fatalf("notify_url %q 应建单成功，得到 %d %s", bare, response.Code, response.Body.String())
		}
	}
}

// 内网拒绝由 URLGuard 负责，而这个测试环境只挂最小依赖（没有 guard 链），
// 所以这里不重复断言；URLGuard 自身的行为见 internal/payment/service 的
// TestURLGuardRejectsInternalCallbackHosts。

func TestPayCloseRejectsReplayedSignature(t *testing.T) {
	env := newTestEnv(t, "v2-close-replay", nil)
	order := env.createOrder("ORDER-CLOSE", 100, paymentmodel.StatusPending)
	form := env.signedForm(map[string]string{"trade_no": order.TradeNo})
	first := env.decode(env.post("/api/pay/close", form))
	if first["code"] != float64(0) {
		t.Fatalf("first close: %v", first)
	}
	second := env.decode(env.post("/api/pay/close", form))
	if second["code"] != float64(-3) || !strings.Contains(second["msg"].(string), "重复请求") {
		t.Fatalf("replayed close: %v", second)
	}
}

func TestPayCreateReportsMissingChannel(t *testing.T) {
	env := newTestEnv(t, "v2-create-nochannel", stubStarter{err: channelrouter.ErrNoAvailableChannel})
	form := env.signedForm(map[string]string{
		"out_trade_no": "ORDER-NOCHANNEL", "notify_url": "https://merchant.example/notify",
		"name": "test", "money": "1.00", "type": "alipay", "clientip": "127.0.0.1",
	})
	payload := env.decode(env.post("/api/pay/create", form))
	if payload["code"] != float64(-1) || payload["msg"] != "没有可用的支付通道" {
		t.Fatalf("payload: %v", payload)
	}
}

func TestUnknownMethodReturnsMinusFive(t *testing.T) {
	env := newTestEnv(t, "v2-unknown", nil)
	response := env.post("/api/pay/unknown", url.Values{"pid": {"1001"}})
	payload := env.decode(response)
	if payload["code"] != float64(-5) {
		t.Fatalf("payload: %v", payload)
	}
}

func verifySignedResponse(t *testing.T, body []byte, platformPEM string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	signature, ok := payload["sign"].(string)
	if !ok || signature == "" {
		t.Fatalf("response is not signed: %s", body)
	}
	publicKey, err := signing.ParseRSAPublicKeyPEM(platformPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !signing.VerifyRSA(payload, publicKey, signature) {
		t.Fatalf("response signature did not verify: %s", body)
	}
	return payload
}

func TestWriteOrderErrorSurfacesPolicyRejection(t *testing.T) {
	env := newTestEnv(t, "v2-rejection", nil)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/pay/create", nil)
	service := New(Deps{DB: env.db, Cipher: env.cipher})
	service.writeOrderError(&request{ctx: ctx, method: "pay/create"}, "ORDER-1", paymentservice.Rejection{Reason: "请先完成实名认证"})
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["code"] != float64(-1) || payload["msg"] != "请先完成实名认证" {
		t.Fatalf("payload: %v", payload)
	}
}

// TestPayCreateJumpReturnsLandingURLWithoutStartingChannel pins Pay.php:521-524
// and :304: method=jump — including a jump device forcing it — answers the
// pay/submit landing URL and does not call the channel starter. Starting the
// plugin here exposes its native action (qrcode for Alipay/WeChat) as pay_type,
// which jump-only clients such as new-api's RSA checkout reject.
func TestPayCreateJumpReturnsLandingURLWithoutStartingChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]string
	}{
		{name: "method-jump", fields: map[string]string{"type": "alipay", "method": "jump"}},
		{name: "device-jump-overrides-jsapi", fields: map[string]string{"type": "alipay", "method": "jsapi", "device": "jump"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A starter that would fail the request if it were called.
			env := newTestEnv(t, "v2-create-jump-"+tc.name, stubStarter{err: channelrouter.ErrNoAvailableChannel})
			fields := map[string]string{
				"out_trade_no": "ORDER-JUMP-" + tc.name, "notify_url": "https://merchant.example/notify",
				"name": "jump order", "money": "1.00", "clientip": "127.0.0.1",
			}
			for key, value := range tc.fields {
				fields[key] = value
			}
			response := env.post("/api/pay/create", env.signedForm(fields))
			if response.Code != http.StatusOK {
				t.Fatalf("status: %d %s", response.Code, response.Body.String())
			}
			payload := verifySignedResponse(t, response.Body.Bytes(), env.platformPEM)
			if payload["code"] != float64(0) {
				t.Fatalf("code: %v body=%s", payload["code"], response.Body.String())
			}
			tradeNo, _ := payload["trade_no"].(string)
			if tradeNo == "" {
				t.Fatalf("trade_no missing: %v", payload)
			}
			if payload["pay_type"] != "jump" {
				t.Fatalf("pay_type = %v, want jump (Pay.php:521-524)", payload["pay_type"])
			}
			want := "https://pay.example/pay/submit/" + tradeNo + "/"
			if payload["pay_info"] != want {
				t.Fatalf("pay_info = %v, want %s", payload["pay_info"], want)
			}
			var order paymentmodel.Order
			if err := env.db.Where("trade_no = ?", tradeNo).First(&order).Error; err != nil {
				t.Fatal(err)
			}
			if order.Status != paymentmodel.StatusPending {
				t.Fatalf("order status = %s, want pending: jump create must not start the channel", order.Status)
			}
			var attempts int64
			if err := env.db.Model(&paymentmodel.Attempt{}).Where("order_id = ?", order.ID).Count(&attempts).Error; err != nil {
				t.Fatal(err)
			}
			if attempts != 0 {
				t.Fatalf("payment attempts = %d, want 0", attempts)
			}
		})
	}
}

// TestPayCreateSerializesStructuredPayInfoAsJSONString pins Payment.php:238-240:
// a non-scalar pay_info is json_encode()d before response signing, so SDKs that
// type pay_info as a string can read JSAPI/app parameter objects.
func TestPayCreateSerializesStructuredPayInfoAsJSONString(t *testing.T) {
	env := newTestEnv(t, "v2-create-jsapi-payinfo", stubStarter{result: paymentorchestrator.Result{
		Action: pluginpayment.Action{
			Type: pluginpayment.ActionJSAPI,
			Data: map[string]string{
				"appId": "wx1234567890", "timeStamp": "1767225600", "nonceStr": "n1",
				"package": "prepay_id=wx1", "signType": "RSA", "paySign": "sig",
			},
		},
	}})
	fields := map[string]string{
		"out_trade_no": "ORDER-JSAPI-PAYINFO", "notify_url": "https://merchant.example/notify",
		"name": "jsapi order", "money": "0.50", "type": "wxpay", "method": "jsapi",
		"sub_openid": "oUpF8uMuAJO_M2pxb1Q9zNjWeS6o", "clientip": "127.0.0.1",
	}
	response := env.post("/api/pay/create", env.signedForm(fields))
	if response.Code != http.StatusOK {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	payload := verifySignedResponse(t, response.Body.Bytes(), env.platformPEM)
	if payload["code"] != float64(0) {
		t.Fatalf("code: %v body=%s", payload["code"], response.Body.String())
	}
	if payload["pay_type"] != "jsapi" {
		t.Fatalf("pay_type = %v, want jsapi", payload["pay_type"])
	}
	text, ok := payload["pay_info"].(string)
	if !ok {
		t.Fatalf("pay_info type = %T, want a JSON string (Payment.php:238-240)", payload["pay_info"])
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(text), &params); err != nil {
		t.Fatalf("pay_info is not valid JSON: %q: %v", text, err)
	}
	if params["appId"] != "wx1234567890" || params["paySign"] != "sig" || params["package"] != "prepay_id=wx1" {
		t.Fatalf("decoded pay_info = %v", params)
	}
}

func (env *testEnv) postRaw(path, contentType string, body []byte) *httptest.ResponseRecorder {
	env.t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", contentType)
	env.router.ServeHTTP(response, request)
	return response
}

func (env *testEnv) postJSON(path string, payload map[string]any) *httptest.ResponseRecorder {
	env.t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		env.t.Fatal(err)
	}
	return env.postRaw(path, "application/json; charset=utf-8", body)
}

// signedJSONPayload signs a flat V2 parameter set exactly like a form request,
// then returns it as a JSON object with the named fields encoded as JSON
// numbers. The numbers keep the same literal digits as the signed strings, so
// the canonical signature must still verify after decoding.
func signedJSONPayload(t *testing.T, env *testEnv, fields map[string]string, numeric ...string) map[string]any {
	t.Helper()
	values := map[string]string{
		"pid": "1001", "timestamp": strconv.FormatInt(env.now.Unix(), 10), "sign_type": "RSA",
	}
	for name, value := range fields {
		values[name] = value
	}
	signature, err := SignValuesRSA(values, env.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	values["sign"] = signature
	payload := make(map[string]any, len(values))
	for name, value := range values {
		payload[name] = value
	}
	for _, name := range numeric {
		if text, ok := payload[name].(string); ok {
			payload[name] = json.Number(text)
		}
	}
	return payload
}

// TestPayQueryAcceptsJSONRequests covers the JSON request extension: the same
// signed parameters can arrive as an application/json flat object, with numbers
// keeping their literal digits for the canonical signature.
func TestPayQueryAcceptsJSONRequests(t *testing.T) {
	env := newTestEnv(t, "v2-json-query", nil)
	order := env.createOrder("ORDER-JSON-QUERY", 1234, paymentmodel.StatusPaid)
	payload := signedJSONPayload(t, env, map[string]string{"trade_no": order.TradeNo}, "pid", "timestamp")
	response := env.postJSON("/api/pay/query", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	decoded := verifySignedResponse(t, response.Body.Bytes(), env.platformPEM)
	if decoded["code"] != float64(0) {
		t.Fatalf("code: %v body=%s", decoded["code"], response.Body.String())
	}
	if decoded["trade_no"] != order.TradeNo || decoded["money"] != "12.34" || decoded["status"] != float64(1) {
		t.Fatalf("payload: %v", decoded)
	}
}

// TestPayCreateAcceptsJSONRequest runs a state-changing V2 method with a JSON
// body, including numeric pid/timestamp/money fields, and verifies the signed
// response.
func TestPayCreateAcceptsJSONRequest(t *testing.T) {
	env := newTestEnv(t, "v2-json-create", nil)
	payload := signedJSONPayload(t, env, map[string]string{
		"out_trade_no": "ORDER-JSON-CREATE", "notify_url": "https://merchant.example/notify",
		"name": "json order", "money": "1.25", "type": "alipay", "method": "jump", "clientip": "127.0.0.1",
	}, "pid", "timestamp", "money")
	response := env.postJSON("/api/pay/create", payload)
	if response.Code != http.StatusOK {
		t.Fatalf("status: %d %s", response.Code, response.Body.String())
	}
	decoded := verifySignedResponse(t, response.Body.Bytes(), env.platformPEM)
	if decoded["code"] != float64(0) {
		t.Fatalf("code: %v body=%s", decoded["code"], response.Body.String())
	}
	tradeNo, _ := decoded["trade_no"].(string)
	if decoded["pay_type"] != "jump" || decoded["pay_info"] != "https://pay.example/pay/submit/"+tradeNo+"/" {
		t.Fatalf("payload: %v", decoded)
	}
	var count int64
	if err := env.db.Model(&paymentmodel.Order{}).Where("out_trade_no = ? AND amount = ?", "ORDER-JSON-CREATE", 125).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("orders matching JSON create = %d, want 1", count)
	}
}

// TestMalformedJSONRequestIsRejectedUnsigned pins the failure shape for a JSON
// body that cannot become a flat string map: -4 and the upstream unsigned
// {code,msg} envelope.
func TestMalformedJSONRequestIsRejectedUnsigned(t *testing.T) {
	env := newTestEnv(t, "v2-json-malformed", nil)
	for _, tc := range []struct{ name, body string }{
		{name: "truncated", body: `{"pid":1001`},
		{name: "top-level-array", body: `[1,2,3]`},
		{name: "nested-object", body: `{"pid":1001,"extra":{"x":1}}`},
		{name: "trailing-value", body: `{"pid":1001} {"pid":1001}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := env.postRaw("/api/pay/query", "application/json", []byte(tc.body))
			decoded := env.decode(response)
			if decoded["code"] != float64(-4) {
				t.Fatalf("payload: %v", decoded)
			}
			for _, key := range []string{"timestamp", "sign_type", "sign"} {
				if _, exists := decoded[key]; exists {
					t.Fatalf("malformed JSON error unexpectedly signed: %v", decoded)
				}
			}
		})
	}
}
