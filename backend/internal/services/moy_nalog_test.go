package services

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/spark-school/backend/internal/config"
	"github.com/spark-school/backend/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type fakeNalogCall struct {
	Method  string
	Path    string
	Body    map[string]any
	Headers map[string]string
}

type fakeNalogServer struct {
	mu            sync.Mutex
	calls         []fakeNalogCall
	failIncome    error
	failCancel    error
	failNext401   bool
	failRefresh   bool
	accessToken   string
	refreshToken  string
	receiptSeq    int
}

func newFakeNalogServer() *fakeNalogServer {
	return &fakeNalogServer{
		accessToken:  "tok-initial-1",
		refreshToken: "ref-initial-1",
	}
}

func (f *fakeNalogServer) transport(ctx context.Context, method, path string, body map[string]any, headers map[string]string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	hdrCopy := make(map[string]string, len(headers))
	for k, v := range headers {
		hdrCopy[k] = v
	}
	f.calls = append(f.calls, fakeNalogCall{Method: method, Path: path, Body: body, Headers: hdrCopy})

	switch path {
	case "/auth/lkfl":
		return map[string]any{
			"token":         f.accessToken,
			"refreshToken":  f.refreshToken,
			"tokenExpireIn": "2099-01-01T00:00:00Z",
			"profile":       map[string]any{"inn": "780739313219", "displayName": "Васюнин И. О."},
		}, nil
	case "/auth/token":
		if f.failRefresh {
			return nil, &MoyNalogError{Message: "HTTP 401: invalid refresh token", StatusCode: http.StatusUnauthorized}
		}
		f.accessToken = "tok-refreshed-2"
		f.refreshToken = "ref-refreshed-2"
		return map[string]any{
			"token":         f.accessToken,
			"refreshToken":  f.refreshToken,
			"tokenExpireIn": "2099-01-01T00:00:00Z",
		}, nil
	}

	if f.failNext401 {
		f.failNext401 = false
		return nil, &MoyNalogError{Message: "HTTP 401: expired", StatusCode: http.StatusUnauthorized}
	}
	if !strings.HasPrefix(headers["Authorization"], "Bearer ") {
		return nil, &MoyNalogError{Message: "HTTP 401: missing bearer", StatusCode: http.StatusUnauthorized}
	}

	switch path {
	case "/user":
		return map[string]any{"inn": "780739313219", "displayName": "Васюнин И. О.", "status": "ACTIVE"}, nil
	case "/income":
		if f.failIncome != nil {
			return nil, f.failIncome
		}
		f.receiptSeq++
		return map[string]any{"approvedReceiptUuid": fmt.Sprintf("rcpt-uuid-%d", f.receiptSeq)}, nil
	case "/cancel":
		if f.failCancel != nil {
			return nil, f.failCancel
		}
		return map[string]any{"requestResult": "OK", "receiptUuid": body["receiptUuid"]}, nil
	default:
		return nil, fmt.Errorf("unexpected path: %s %s", method, path)
	}
}

func (f *fakeNalogServer) countPath(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Path == path {
			n++
		}
	}
	return n
}

func (f *fakeNalogServer) authPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c.Path, "/auth/") {
			out = append(out, c.Path)
		}
	}
	return out
}

func openTestSQLiteDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.PaymentTransaction{},
		&models.FiscalReceipt{},
		&models.NPDAuthState{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

func testNPDConfig() *config.Config {
	return &config.Config{
		AdminTelegramID: 999000,
		NPDEnabled:      true,
		NPDINN:          "780739313219",
		NPDPassword:     "test-secret-pw",
		NPDPaymentType:  "CASH",
		NPDAPIBase:      DefaultMoyNalogAPIBase,
	}
}

func TestMoyNalogClient_AuthCachingRefreshAnd401Retry(t *testing.T) {
	db := openTestSQLiteDB(t)
	cfg := testNPDConfig()
	fns := newFakeNalogServer()
	ctx := context.Background()

	c1 := NewMoyNalogClient(cfg, db, fns.transport)
	if !c1.Configured() {
		t.Fatal("expected client to be configured")
	}
	if got := MaskINN("780739313219"); got != "7807****19" {
		t.Fatalf("MaskINN = %q, want 7807****19", got)
	}

	// First call authenticates via /auth/lkfl and persists tokens into npd_auth_state
	res, err := c1.CreateIncome(ctx, IncomeRequest{
		Name:      "Тариф Базовый",
		AmountRub: 3333,
	})
	if err != nil {
		t.Fatalf("CreateIncome failed: %v", err)
	}
	if res.UUID != "rcpt-uuid-1" {
		t.Fatalf("UUID = %q, want rcpt-uuid-1", res.UUID)
	}
	wantPrint := "https://lknpd.nalog.ru/api/v1/receipt/780739313219/rcpt-uuid-1/print"
	if res.PrintURL != wantPrint {
		t.Fatalf("PrintURL = %q, want %q", res.PrintURL, wantPrint)
	}

	var stored models.NPDAuthState
	if err := db.Where("id = ?", 1).First(&stored).Error; err != nil {
		t.Fatalf("expected persisted npd_auth_state: %v", err)
	}
	if stored.AccessToken != "tok-initial-1" || stored.RefreshToken != "ref-initial-1" {
		t.Fatalf("unexpected persisted tokens: %+v", stored)
	}

	// Verify /income payload format
	var incomeBody map[string]any
	for _, call := range fns.calls {
		if call.Path == "/income" {
			incomeBody = call.Body
		}
	}
	if incomeBody["paymentType"] != "CASH" {
		t.Fatalf("paymentType = %v, want CASH", incomeBody["paymentType"])
	}
	if incomeBody["totalAmount"] != "3333" {
		t.Fatalf("totalAmount = %v, want 3333", incomeBody["totalAmount"])
	}
	opTime := stringVal(incomeBody["operationTime"])
	reqTime := stringVal(incomeBody["requestTime"])
	if opTime > reqTime || strings.Contains(opTime, ".") || !strings.HasSuffix(opTime, "+03:00") {
		t.Fatalf("invalid timestamps: op=%q req=%q", opTime, reqTime)
	}

	// Second client instance reuses cached token from DB with NO extra /auth/* call
	c2 := NewMoyNalogClient(cfg, db, fns.transport)
	if _, err := c2.GetProfile(ctx); err != nil {
		t.Fatalf("GetProfile failed: %v", err)
	}
	if got := fns.authPaths(); len(got) != 1 || got[0] != "/auth/lkfl" {
		t.Fatalf("expected single /auth/lkfl call, got %v", got)
	}

	// Force 401 -> refreshes via /auth/token and retries once
	fns.failNext401 = true
	prof, err := c2.GetProfile(ctx)
	if err != nil {
		t.Fatalf("GetProfile after 401 failed: %v", err)
	}
	if prof["inn"] != "780739313219" {
		t.Fatalf("unexpected profile: %+v", prof)
	}
	gotAuth := fns.authPaths()
	if len(gotAuth) != 2 || gotAuth[1] != "/auth/token" {
		t.Fatalf("expected [/auth/lkfl, /auth/token], got %v", gotAuth)
	}

	// Cancel receipt payload check
	if _, err := c2.CancelReceipt(ctx, "rcpt-uuid-1", CancelReasonRefund, time.Now()); err != nil {
		t.Fatalf("CancelReceipt failed: %v", err)
	}
	if fns.countPath("/cancel") != 1 {
		t.Fatalf("expected 1 /cancel call, got %d", fns.countPath("/cancel"))
	}
}

func TestNPDReceiptService_IdempotentConcurrentAndUserDelivery(t *testing.T) {
	db := openTestSQLiteDB(t)
	cfg := testNPDConfig()
	fns := newFakeNalogServer()
	ctx := context.Background()

	user := models.User{
		TelegramID: 555123,
		Username:   "spark_student",
		FirstName:  "Иван",
		Tier:       "accelerator",
		HasAccess:  true,
		PaidAmount: 9990,
	}
	db.Create(&user)

	pt := models.PaymentTransaction{
		PaymentID:  "yk-conc-1",
		TelegramID: 555123,
		Username:   "spark_student",
		Tier:       "accelerator",
		Amount:     9990,
		Status:     "SUCCESS",
		Currency:   "RUB",
		Source:     "yookassa",
		CreatedAt:  time.Now(),
	}
	db.Create(&pt)

	var mu sync.Mutex
	studentDelivered := 0
	adminAlerts := 0

	svc := NewNPDReceiptService(
		db,
		cfg,
		NewMoyNalogClient(cfg, db, fns.transport),
		func(telegramID int64, tier string, amount float64, receiptURL, receiptNumber, serviceName string) error {
			mu.Lock()
			studentDelivered++
			mu.Unlock()
			if telegramID != 555123 || receiptNumber != "rcpt-uuid-1" || !strings.Contains(receiptURL, "rcpt-uuid-1/print") {
				t.Errorf("unexpected fiscal delivery args: tg=%d num=%q url=%q", telegramID, receiptNumber, receiptURL)
			}
			return nil
		},
		func(telegramID int64, message string) error {
			mu.Lock()
			adminAlerts++
			mu.Unlock()
			return nil
		},
	)

	var wg sync.WaitGroup
	results := make([]*NPDIssueResult, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], _ = svc.IssueForPayment(ctx, "yk-conc-1", true, true)
		}(i)
	}
	wg.Wait()

	if got := fns.countPath("/income"); got != 1 {
		t.Fatalf("expected strictly 1 /income call under concurrency, got %d", got)
	}
	if studentDelivered != 1 {
		t.Fatalf("expected 1 student Telegram delivery, got %d", studentDelivered)
	}
	if adminAlerts != 1 {
		t.Fatalf("expected 1 admin notification, got %d", adminAlerts)
	}

	// Verify DB state across payment_transactions, users, fiscal_receipts
	var reloadedPT models.PaymentTransaction
	db.Where("payment_id = ?", "yk-conc-1").First(&reloadedPT)
	if reloadedPT.NPDReceiptStatus != "issued" || reloadedPT.NPDReceiptUUID != "rcpt-uuid-1" {
		t.Fatalf("unexpected payment_transaction state: %+v", reloadedPT)
	}

	var reloadedUser models.User
	db.Where("telegram_id = ?", 555123).First(&reloadedUser)
	if !reloadedUser.ReceiptIssued || reloadedUser.ReceiptNumber != "rcpt-uuid-1" || !strings.Contains(reloadedUser.ReceiptURL, "rcpt-uuid-1/print") {
		t.Fatalf("expected user receipt fields updated, got: %+v", reloadedUser)
	}

	var fiscalCount int64
	db.Model(&models.FiscalReceipt{}).Where("payment_id = ?", "yk-conc-1").Count(&fiscalCount)
	if fiscalCount != 1 {
		t.Fatalf("expected 1 fiscal_receipts audit row, got %d", fiscalCount)
	}

	// Re-issuing must be idempotent
	again, err := svc.IssueForPayment(ctx, "yk-conc-1", true, true)
	if err != nil || again.Status != "already_issued" {
		t.Fatalf("expected already_issued on repeat, got res=%+v err=%v", again, err)
	}
	if fns.countPath("/income") != 1 {
		t.Fatalf("repeat call must not hit /income again")
	}

	// Cancel receipt and verify idempotent re-cancel
	cancelRes, err := svc.CancelForPayment(ctx, "yk-conc-1", CancelReasonRefund, false)
	if err != nil || cancelRes.Status != "canceled" {
		t.Fatalf("expected canceled, got res=%+v err=%v", cancelRes, err)
	}
	cancelAgain, err := svc.CancelForPayment(ctx, "yk-conc-1", CancelReasonRefund, false)
	if err != nil || cancelAgain.Status != "already_canceled" {
		t.Fatalf("expected already_canceled, got res=%+v err=%v", cancelAgain, err)
	}
}

func TestNPDReceiptService_OutageRecoveryAndLegacySkipped(t *testing.T) {
	db := openTestSQLiteDB(t)
	cfg := testNPDConfig()
	fns := newFakeNalogServer()
	ctx := context.Background()

	// Legacy historical payment must NOT be picked up by SyncPending
	db.Create(&models.PaymentTransaction{
		PaymentID:        "RECEIPT_OLD_1",
		TelegramID:       1001,
		Tier:             "accelerator",
		Amount:           6900,
		Status:           "SUCCESS",
		Currency:         "RUB",
		NPDReceiptStatus: "legacy",
		CreatedAt:        time.Now().Add(-24 * time.Hour),
	})

	// New payment during FNS 503 outage
	db.Create(&models.PaymentTransaction{
		PaymentID:  "RECEIPT_NEW_1",
		TelegramID: 2002,
		Tier:       "basic",
		Amount:     3333,
		Status:     "SUCCESS",
		Currency:   "RUB",
		CreatedAt:  time.Now(),
	})

	svc := NewNPDReceiptService(db, cfg, NewMoyNalogClient(cfg, db, fns.transport), nil, nil)

	fns.failIncome = &MoyNalogError{Message: "HTTP 503: FNS maintenance", StatusCode: http.StatusServiceUnavailable}
	res, err := svc.IssueForPayment(ctx, "RECEIPT_NEW_1", false, false)
	if err == nil || res.Status != "failed" {
		t.Fatalf("expected failed during 503 outage, got res=%+v err=%v", res, err)
	}

	st := svc.GetStatus(ctx)
	if st.Stats.Failed != 1 || st.Stats.PendingMissing != 1 || st.Stats.Legacy != 1 {
		t.Fatalf("unexpected stats: %+v", st.Stats)
	}

	// FNS recovers -> SyncPending issues ONLY the new failed payment, skips legacy
	fns.failIncome = nil
	syncRes := svc.SyncPending(ctx, 50, false, false)
	if syncRes.Processed != 1 || syncRes.Issued != 1 || syncRes.Failed != 0 {
		t.Fatalf("unexpected sync result: %+v", syncRes)
	}
	if fns.countPath("/income") != 2 { // 1 failed attempt + 1 retry
		t.Fatalf("expected 2 total /income calls, got %d", fns.countPath("/income"))
	}

	// Second SyncPending finds nothing left
	syncRes2 := svc.SyncPending(ctx, 50, false, false)
	if syncRes2.Processed != 0 {
		t.Fatalf("expected 0 pending after recovery, got %d", syncRes2.Processed)
	}
}
