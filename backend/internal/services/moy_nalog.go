package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spark-school/backend/internal/config"
	"github.com/spark-school/backend/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	DefaultMoyNalogAPIBase = "https://lknpd.nalog.ru/api/v1"
	CancelReasonRefund     = "Возврат средств"
	CancelReasonMistake    = "Чек сформирован ошибочно"
	moyNalogUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxNalogResponseBytes  = 1 << 20 // 1 MB
)

// ErrNPDTimeoutUncertain signals that an FNS request timed out after it may have
// been accepted server-side, so automatic retries should NOT blindly duplicate it.
var ErrNPDTimeoutUncertain = errors.New("fns request timed out with uncertain outcome")

// MoyNalogError represents an error returned while communicating with FNS 'Мой налог'.
type MoyNalogError struct {
	Message          string
	StatusCode       int
	UncertainTimeout bool
}

func (e *MoyNalogError) Error() string {
	return e.Message
}

func (e *MoyNalogError) Unwrap() error {
	if e.UncertainTimeout {
		return ErrNPDTimeoutUncertain
	}
	return nil
}

// MoyNalogTransport is an injectable transport for offline testing.
type MoyNalogTransport func(ctx context.Context, method, path string, body map[string]any, headers map[string]string) (map[string]any, error)

// MaskINN masks middle digits of a 10- or 12-digit INN for safe display.
func MaskINN(inn string) string {
	var b strings.Builder
	for _, r := range inn {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	if len(digits) == 0 {
		return ""
	}
	if len(digits) <= 6 {
		return "***"
	}
	return digits[:4] + "****" + digits[len(digits)-2:]
}

func mskLocation() *time.Location {
	return time.FixedZone("MSK", 3*3600)
}

func formatMoyNalogTimestamp(when time.Time, maxTS *time.Time) string {
	tz := mskLocation()
	cur := when
	if cur.IsZero() {
		cur = time.Now().In(tz)
	} else {
		cur = cur.In(tz)
	}
	if maxTS != nil && !maxTS.IsZero() {
		bound := maxTS.In(tz)
		if cur.After(bound) {
			cur = bound
		}
	}
	return cur.Format("2006-01-02T15:04:05-07:00")
}

func parseExpireAt(raw any, now time.Time) time.Time {
	if now.IsZero() {
		now = time.Now()
	}
	switch v := raw.(type) {
	case float64:
		if v > 1_000_000_000 {
			return time.Unix(int64(v), 0)
		}
		sec := v
		if sec < 60 {
			sec = 60
		}
		return now.Add(time.Duration(sec) * time.Second)
	case int64:
		if v > 1_000_000_000 {
			return time.Unix(v, 0)
		}
		sec := v
		if sec < 60 {
			sec = 60
		}
		return now.Add(time.Duration(sec) * time.Second)
	case string:
		text := strings.TrimSpace(v)
		if text != "" {
			layouts := []string{
				time.RFC3339Nano,
				time.RFC3339,
				"2006-01-02T15:04:05.999999999",
				"2006-01-02T15:04:05",
			}
			for _, layout := range layouts {
				if parsed, err := time.Parse(layout, text); err == nil {
					return parsed
				}
			}
		}
	}
	return now.Add(50 * time.Minute)
}

func truncateRunes(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen])
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNPDTimeoutUncertain) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") || strings.Contains(lower, "deadline exceeded")
}

// MoyNalogClient is a thread-safe client for FNS 'Мой налог' (lknpd.nalog.ru/api/v1).
type MoyNalogClient struct {
	enabled         bool
	inn             string
	password        string
	envRefreshToken string
	paymentType     string
	apiBase         string
	explicitDevice  string

	db         *gorm.DB
	httpClient *http.Client
	transport  MoyNalogTransport

	mu            sync.Mutex
	deviceID      string
	accessToken   string
	refreshToken  string
	tokenExpireAt time.Time
}

// NewMoyNalogClient constructs a MoyNalogClient from application Config and DB.
func NewMoyNalogClient(cfg *config.Config, db *gorm.DB, transport ...MoyNalogTransport) *MoyNalogClient {
	c := &MoyNalogClient{
		enabled:     true,
		paymentType: "CASH",
		apiBase:     DefaultMoyNalogAPIBase,
		db:          db,
		httpClient: &http.Client{
			Timeout: 25 * time.Second,
		},
	}
	if cfg != nil {
		c.enabled = cfg.NPDEnabled
		c.inn = cfg.NPDINN
		c.password = cfg.NPDPassword
		c.envRefreshToken = strings.TrimSpace(cfg.NPDRefreshToken)
		if cfg.NPDPaymentType == "ACCOUNT" {
			c.paymentType = "ACCOUNT"
		}
		if strings.TrimSpace(cfg.NPDAPIBase) != "" {
			c.apiBase = strings.TrimRight(strings.TrimSpace(cfg.NPDAPIBase), "/")
		}
		c.explicitDevice = strings.TrimSpace(cfg.NPDDeviceID)
	}
	if len(transport) > 0 && transport[0] != nil {
		c.transport = transport[0]
	} else {
		c.transport = c.doHTTP
	}

	c.initDeviceAndTokens()
	return c
}

func (c *MoyNalogClient) initDeviceAndTokens() {
	var stored models.NPDAuthState
	hasStored := false
	if c.db != nil {
		if err := c.db.Where("id = ?", 1).First(&stored).Error; err == nil {
			hasStored = true
		}
	}

	if c.explicitDevice != "" {
		c.deviceID = c.explicitDevice
	} else if hasStored && strings.TrimSpace(stored.DeviceID) != "" {
		c.deviceID = strings.TrimSpace(stored.DeviceID)
	} else {
		sum := sha256.Sum256([]byte("spark-npd:" + c.inn))
		c.deviceID = hex.EncodeToString(sum[:])[:21]
	}

	if hasStored {
		c.accessToken = strings.TrimSpace(stored.AccessToken)
		c.refreshToken = strings.TrimSpace(stored.RefreshToken)
		if stored.TokenExpireAt != nil {
			c.tokenExpireAt = *stored.TokenExpireAt
		}
	}
	if c.refreshToken == "" {
		c.refreshToken = c.envRefreshToken
	}
}

// Configured reports whether FNS 'Мой налог' auto-receipts are enabled and have credentials.
func (c *MoyNalogClient) Configured() bool {
	if c == nil || !c.enabled || c.inn == "" {
		return false
	}
	if c.password != "" || c.refreshToken != "" {
		return true
	}
	if c.db != nil {
		var stored models.NPDAuthState
		if err := c.db.Where("id = ?", 1).First(&stored).Error; err == nil {
			return strings.TrimSpace(stored.RefreshToken) != ""
		}
	}
	return false
}

// INN returns the configured taxpayer INN (digits only).
func (c *MoyNalogClient) INN() string {
	if c == nil {
		return ""
	}
	return c.inn
}

// PaymentType returns CASH or ACCOUNT.
func (c *MoyNalogClient) PaymentType() string {
	if c == nil || c.paymentType == "" {
		return "CASH"
	}
	return c.paymentType
}

// ReceiptPrintURL returns the public FNS printable receipt URL.
func (c *MoyNalogClient) ReceiptPrintURL(receiptUUID string) string {
	return fmt.Sprintf("%s/receipt/%s/%s/print", c.apiBase, c.inn, strings.TrimSpace(receiptUUID))
}

// ReceiptJSONURL returns the public FNS receipt JSON URL.
func (c *MoyNalogClient) ReceiptJSONURL(receiptUUID string) string {
	return fmt.Sprintf("%s/receipt/%s/%s/json", c.apiBase, c.inn, strings.TrimSpace(receiptUUID))
}

func (c *MoyNalogClient) deviceInfo() map[string]any {
	return map[string]any{
		"sourceDeviceId": c.deviceID,
		"sourceType":     "WEB",
		"appVersion":     "1.0.0",
		"metaDetails": map[string]any{
			"userAgent": moyNalogUserAgent,
		},
	}
}

func (c *MoyNalogClient) doHTTP(ctx context.Context, method, path string, body map[string]any, headers map[string]string) (map[string]any, error) {
	url := c.apiBase + path
	var reqBody io.Reader
	if body != nil {
		payloadBytes, err := json.Marshal(body)
		if err != nil {
			return nil, &MoyNalogError{Message: fmt.Sprintf("marshal error: %v", err)}
		}
		reqBody = bytes.NewReader(payloadBytes)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, &MoyNalogError{Message: fmt.Sprintf("request build error: %v", err)}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &MoyNalogError{
			Message:          fmt.Sprintf("Сетевая ошибка ФНС: %v", err),
			UncertainTimeout: isTimeoutError(err),
		}
	}
	defer resp.Body.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxNalogResponseBytes))
	if err != nil {
		return nil, &MoyNalogError{
			Message:          fmt.Sprintf("Ошибка чтения ответа ФНС: %v", err),
			StatusCode:       resp.StatusCode,
			UncertainTimeout: isTimeoutError(err),
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractFNSHTTPMessage(resp.StatusCode, rawBytes)
		return nil, &MoyNalogError{Message: msg, StatusCode: resp.StatusCode}
	}

	trimmed := bytes.TrimSpace(rawBytes)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}

	var parsed map[string]any
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return nil, &MoyNalogError{Message: "Некорректный JSON-ответ от ФНС", StatusCode: resp.StatusCode}
	}
	return parsed, nil
}

func extractFNSHTTPMessage(statusCode int, raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" {
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err == nil {
			for _, key := range []string{"message", "error", "code"} {
				if v, ok := parsed[key]; ok && v != nil {
					if s := strings.TrimSpace(fmt.Sprintf("%v", v)); s != "" {
						return fmt.Sprintf("HTTP %d: %s", statusCode, truncateRunes(s, 240))
					}
				}
			}
		}
		return fmt.Sprintf("HTTP %d: %s", statusCode, truncateRunes(trimmed, 240))
	}
	return fmt.Sprintf("HTTP %d", statusCode)
}

func (c *MoyNalogClient) rawCall(ctx context.Context, method, path string, body map[string]any, extraHeaders map[string]string) (map[string]any, error) {
	reqHeaders := map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
		"User-Agent":   moyNalogUserAgent,
		"Referer":      "https://lknpd.nalog.ru/sales",
	}
	for k, v := range extraHeaders {
		reqHeaders[k] = v
	}

	res, err := c.transport(ctx, method, path, body, reqHeaders)
	if err != nil {
		var mnErr *MoyNalogError
		if errors.As(err, &mnErr) {
			return nil, mnErr
		}
		return nil, &MoyNalogError{
			Message:          fmt.Sprintf("Ошибка запроса к ФНС: %v", err),
			UncertainTimeout: isTimeoutError(err),
		}
	}
	if res == nil {
		return map[string]any{}, nil
	}
	return res, nil
}

func (c *MoyNalogClient) applyAuthResponseLocked(data map[string]any, fallbackRefresh string) (string, error) {
	token := strings.TrimSpace(stringVal(data["token"]))
	if token == "" {
		token = strings.TrimSpace(stringVal(data["access_token"]))
	}
	if token == "" {
		return "", &MoyNalogError{Message: "ФНС не вернула access_token при авторизации"}
	}
	refresh := strings.TrimSpace(stringVal(data["refreshToken"]))
	if refresh == "" {
		refresh = strings.TrimSpace(fallbackRefresh)
	}
	if refresh == "" {
		refresh = c.refreshToken
	}

	expireAt := parseExpireAt(data["tokenExpireIn"], time.Now())
	c.accessToken = token
	if refresh != "" {
		c.refreshToken = refresh
	}
	c.tokenExpireAt = expireAt

	if c.db != nil {
		exp := expireAt
		state := models.NPDAuthState{
			ID:            1,
			AccessToken:   c.accessToken,
			RefreshToken:  c.refreshToken,
			TokenExpireAt: &exp,
			DeviceID:      c.deviceID,
			UpdatedAt:     time.Now(),
		}
		_ = c.db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"access_token", "refresh_token", "token_expire_at", "device_id", "updated_at"}),
		}).Create(&state).Error
	}

	return c.accessToken, nil
}

// GetAccessToken obtains or refreshes an FNS bearer token in a thread-safe manner.
func (c *MoyNalogClient) GetAccessToken(ctx context.Context, forceRefresh bool) (string, error) {
	if !c.Configured() {
		return "", &MoyNalogError{Message: "Мой налог (НПД) не настроен (NPD_INN / NPD_PASSWORD)"}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Sync fresher token state from DB (shared between backend and bot containers)
	if c.db != nil {
		var stored models.NPDAuthState
		if err := c.db.Where("id = ?", 1).First(&stored).Error; err == nil {
			if strings.TrimSpace(stored.AccessToken) != "" && stored.TokenExpireAt != nil && stored.TokenExpireAt.After(c.tokenExpireAt) {
				c.accessToken = strings.TrimSpace(stored.AccessToken)
				c.tokenExpireAt = *stored.TokenExpireAt
			}
			if strings.TrimSpace(stored.RefreshToken) != "" {
				c.refreshToken = strings.TrimSpace(stored.RefreshToken)
			}
			if strings.TrimSpace(stored.DeviceID) != "" && c.explicitDevice == "" {
				c.deviceID = strings.TrimSpace(stored.DeviceID)
			}
		}
	}

	now := time.Now()
	if !forceRefresh && c.accessToken != "" && c.tokenExpireAt.After(now.Add(120*time.Second)) {
		return c.accessToken, nil
	}

	var lastErr error
	if c.refreshToken != "" {
		data, err := c.rawCall(ctx, http.MethodPost, "/auth/token", map[string]any{
			"refreshToken": c.refreshToken,
			"deviceInfo":   c.deviceInfo(),
		}, nil)
		if err == nil {
			return c.applyAuthResponseLocked(data, c.refreshToken)
		}
		lastErr = err
		log.Printf("[MoyNalog] /auth/token refresh failed (%v); falling back to password auth", err)
	}

	if c.password != "" {
		data, err := c.rawCall(ctx, http.MethodPost, "/auth/lkfl", map[string]any{
			"username":   c.inn,
			"password":   c.password,
			"deviceInfo": c.deviceInfo(),
		}, nil)
		if err != nil {
			return "", err
		}
		return c.applyAuthResponseLocked(data, "")
	}

	if lastErr != nil {
		return "", lastErr
	}
	return "", &MoyNalogError{Message: "Нет актуального refreshToken и не задан NPD_PASSWORD"}
}

func (c *MoyNalogClient) authedCall(ctx context.Context, method, path string, body map[string]any) (map[string]any, error) {
	token, err := c.GetAccessToken(ctx, false)
	if err != nil {
		return nil, err
	}
	res, err := c.rawCall(ctx, method, path, body, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if err != nil {
		var mnErr *MoyNalogError
		if errors.As(err, &mnErr) && mnErr.StatusCode == http.StatusUnauthorized {
			token, rErr := c.GetAccessToken(ctx, true)
			if rErr != nil {
				return nil, rErr
			}
			return c.rawCall(ctx, method, path, body, map[string]string{
				"Authorization": "Bearer " + token,
			})
		}
		return nil, err
	}
	return res, nil
}

// GetProfile fetches current taxpayer profile from FNS (GET /user).
func (c *MoyNalogClient) GetProfile(ctx context.Context) (map[string]any, error) {
	return c.authedCall(ctx, http.MethodGet, "/user", nil)
}

// IncomeRequest describes parameters for registering a self-employed receipt.
type IncomeRequest struct {
	Name          string
	AmountRub     float64
	OperationTime time.Time
	Quantity      int
	PaymentType   string
}

// IncomeResult contains the FNS receipt UUID and public print/JSON URLs.
type IncomeResult struct {
	UUID     string         `json:"uuid"`
	PrintURL string         `json:"print_url"`
	JSONURL  string         `json:"json_url"`
	Raw      map[string]any `json:"raw,omitempty"`
}

// CreateIncome registers income in FNS 'Мой налог' and returns UUID + receipt URLs.
func (c *MoyNalogClient) CreateIncome(ctx context.Context, req IncomeRequest) (*IncomeResult, error) {
	if req.AmountRub <= 0 || math.IsNaN(req.AmountRub) || math.IsInf(req.AmountRub, 0) {
		return nil, fmt.Errorf("сумма чека должна быть положительной")
	}

	qty := req.Quantity
	if qty < 1 {
		qty = 1
	}

	var amtVal any
	var totalStr string
	roundedInt := math.Round(req.AmountRub)
	if math.Abs(req.AmountRub-roundedInt) < 1e-6 {
		intAmt := int64(roundedInt)
		amtVal = intAmt
		totalStr = strconv.FormatInt(intAmt*int64(qty), 10)
	} else {
		fAmt := math.Round(req.AmountRub*100) / 100
		amtVal = fAmt
		totalFloat := math.Round(fAmt*float64(qty)*100) / 100
		totalStr = strconv.FormatFloat(totalFloat, 'f', -1, 64)
	}

	cleanName := strings.Join(strings.Fields(req.Name), " ")
	if cleanName == "" {
		cleanName = "Информационно-консультационные услуги «так называемый SPARK»"
	}
	cleanName = truncateRunes(cleanName, 128)

	now := time.Now().In(mskLocation())
	reqISO := formatMoyNalogTimestamp(now, nil)
	opISO := formatMoyNalogTimestamp(req.OperationTime, &now)

	ptype := strings.ToUpper(strings.TrimSpace(req.PaymentType))
	if ptype != "CASH" && ptype != "ACCOUNT" {
		ptype = c.PaymentType()
	}

	payload := map[string]any{
		"operationTime": opISO,
		"requestTime":   reqISO,
		"services": []map[string]any{
			{
				"name":     cleanName,
				"amount":   amtVal,
				"quantity": qty,
			},
		},
		"totalAmount": totalStr,
		"client": map[string]any{
			"contactPhone": nil,
			"displayName":  nil,
			"incomeType":   "FROM_INDIVIDUAL",
			"inn":          nil,
		},
		"paymentType":                     ptype,
		"ignoreMaxTotalIncomeRestriction": false,
	}

	data, err := c.authedCall(ctx, http.MethodPost, "/income", payload)
	if err != nil {
		return nil, err
	}

	receiptUUID := strings.TrimSpace(stringVal(data["approvedReceiptUuid"]))
	if receiptUUID == "" {
		return nil, &MoyNalogError{Message: "ФНС не вернула approvedReceiptUuid в ответе /income"}
	}

	return &IncomeResult{
		UUID:     receiptUUID,
		PrintURL: c.ReceiptPrintURL(receiptUUID),
		JSONURL:  c.ReceiptJSONURL(receiptUUID),
		Raw:      data,
	}, nil
}

// CancelReceipt cancels a previously issued FNS receipt via POST /cancel.
func (c *MoyNalogClient) CancelReceipt(ctx context.Context, receiptUUID, comment string, operationTime time.Time) (map[string]any, error) {
	cleanUUID := strings.TrimSpace(receiptUUID)
	if cleanUUID == "" {
		return nil, fmt.Errorf("receipt_uuid обязателен для аннулирования чека")
	}
	reason := comment
	if reason != CancelReasonRefund && reason != CancelReasonMistake {
		reason = CancelReasonRefund
	}

	now := time.Now().In(mskLocation())
	payload := map[string]any{
		"operationTime": formatMoyNalogTimestamp(operationTime, &now),
		"requestTime":   formatMoyNalogTimestamp(now, nil),
		"comment":       reason,
		"receiptUuid":   cleanUUID,
	}
	return c.authedCall(ctx, http.MethodPost, "/cancel", payload)
}

func stringVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// NPDServiceNameForTier builds the FNS receipt line-item description for a SPARK tier (<=128 runes).
func NPDServiceNameForTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "basic":
		return "Информационно-консультационные услуги «так называемый SPARK» (Тариф «Базовый»)"
	case "basic_feedback", "basic_plus":
		return "Информационно-консультационные услуги «так называемый SPARK» (Базовый + 1 раунд ОС)"
	case "vip":
		return "Информационно-консультационные услуги «так называемый SPARK» (Тариф «VIP»)"
	case "audit_essay", "audit":
		return "Информационно-консультационные услуги «так называемый SPARK» (Аудит эссе)"
	default:
		return "Информационно-консультационные услуги «так называемый SPARK» (Тариф «Акселератор»)"
	}
}

// NPDIssueResult captures the outcome of issuing an FNS receipt for a payment.
type NPDIssueResult struct {
	Status           string `json:"status"` // issued, already_issued, skipped, unconfigured, claimed_by_another, failed, not_found
	Reason           string `json:"reason,omitempty"`
	PaymentID        string `json:"payment_id"`
	UUID             string `json:"uuid,omitempty"`
	PrintURL         string `json:"print_url,omitempty"`
	Error            string `json:"error,omitempty"`
	UncertainTimeout bool   `json:"uncertain_timeout,omitempty"`
}

// NPDCancelResult captures the outcome of canceling an FNS receipt.
type NPDCancelResult struct {
	Status    string `json:"status"` // canceled, already_canceled, skipped, unconfigured, failed, not_found
	Reason    string `json:"reason,omitempty"`
	PaymentID string `json:"payment_id"`
	UUID      string `json:"uuid,omitempty"`
	Error     string `json:"error,omitempty"`
}

// NPDSyncResult summarizes a batch retry of pending/failed FNS receipts.
type NPDSyncResult struct {
	Configured bool             `json:"configured"`
	Processed  int              `json:"processed"`
	Issued     int              `json:"issued"`
	Failed     int              `json:"failed"`
	Skipped    int              `json:"skipped"`
	Results    []NPDIssueResult `json:"results,omitempty"`
}

// NPDStats aggregates receipt counters across payment_transactions.
type NPDStats struct {
	Issued         int64 `json:"issued"`
	Failed         int64 `json:"failed"`
	PendingMissing int64 `json:"pending_missing"`
	Canceled       int64 `json:"canceled"`
	Legacy         int64 `json:"legacy"`
}

// NPDStatusResponse is returned by GET /api/v1/admin/npd/status.
type NPDStatusResponse struct {
	Configured  bool     `json:"configured"`
	INNMasked   string   `json:"inn_masked"`
	PaymentType string   `json:"payment_type"`
	Stats       NPDStats `json:"stats"`
}

// NPDReceiptService coordinates atomic, idempotent FNS receipt issuance, DB persistence,
// and Telegram delivery to students and the curator.
type NPDReceiptService struct {
	db                *gorm.DB
	cfg               *config.Config
	client            *MoyNalogClient
	sendFiscalReceipt func(telegramID int64, tier string, amount float64, receiptURL, receiptNumber, serviceName string) error
	notifyAdmin       func(telegramID int64, message string) error
	cancelMu          sync.Mutex
	staleClaimAfter   time.Duration
}

// NewNPDReceiptService creates an NPDReceiptService wired to DB, FNS client, and Telegram senders.
func NewNPDReceiptService(
	db *gorm.DB,
	cfg *config.Config,
	client *MoyNalogClient,
	sendFiscalReceipt func(telegramID int64, tier string, amount float64, receiptURL, receiptNumber, serviceName string) error,
	notifyAdmin func(telegramID int64, message string) error,
) *NPDReceiptService {
	if client == nil {
		client = NewMoyNalogClient(cfg, db)
	}
	return &NPDReceiptService{
		db:                db,
		cfg:               cfg,
		client:            client,
		sendFiscalReceipt: sendFiscalReceipt,
		notifyAdmin:       notifyAdmin,
		staleClaimAfter:   5 * time.Minute,
	}
}

// Client exposes the underlying MoyNalogClient.
func (s *NPDReceiptService) Client() *MoyNalogClient {
	if s == nil {
		return nil
	}
	return s.client
}

// Configured reports whether FNS auto-receipts are configured and enabled.
func (s *NPDReceiptService) Configured() bool {
	return s != nil && s.client != nil && s.client.Configured()
}

// IssueForPayment atomically and idempotently registers an FNS receipt for a confirmed payment,
// saves it to payment_transactions / users / fiscal_receipts, and delivers it to the student in Telegram.
func (s *NPDReceiptService) IssueForPayment(ctx context.Context, paymentID string, notifyStudent bool, notifyAdmin bool) (*NPDIssueResult, error) {
	pid := strings.TrimSpace(paymentID)
	if s == nil || s.db == nil || pid == "" {
		return &NPDIssueResult{Status: "not_found", PaymentID: pid}, nil
	}

	var pay models.PaymentTransaction
	if err := s.db.Where("payment_id = ?", pid).First(&pay).Error; err != nil {
		return &NPDIssueResult{Status: "not_found", PaymentID: pid}, nil
	}

	if pay.Status != "SUCCESS" || pay.Amount <= 0 {
		return &NPDIssueResult{Status: "skipped", Reason: "non_success_or_zero", PaymentID: pid}, nil
	}
	if pay.Currency != "" && !strings.EqualFold(pay.Currency, "RUB") {
		return &NPDIssueResult{Status: "skipped", Reason: "non_rub_currency", PaymentID: pid}, nil
	}
	if pay.NPDReceiptUUID != "" {
		return &NPDIssueResult{
			Status:    "already_issued",
			PaymentID: pid,
			UUID:      pay.NPDReceiptUUID,
			PrintURL:  pay.NPDReceiptURL,
		}, nil
	}

	if !s.Configured() {
		return &NPDIssueResult{Status: "unconfigured", PaymentID: pid}, nil
	}

	// Atomic claim: guarantees strictly one goroutine/worker calls FNS /income per payment.
	now := time.Now()
	staleBefore := now.Add(-s.staleClaimAfter)
	claimRes := s.db.Model(&models.PaymentTransaction{}).
		Where("payment_id = ? AND status = 'SUCCESS' AND amount > 0 AND npd_receipt_uuid = ''", pid).
		Where("(npd_receipt_status IN ('', 'failed', 'legacy') OR (npd_receipt_status = 'pending' AND (npd_receipt_at IS NULL OR npd_receipt_at < ?)))", staleBefore).
		Updates(map[string]any{
			"npd_receipt_status": "pending",
			"npd_receipt_at":     &now,
			"updated_at":         now,
		})
	if claimRes.Error != nil {
		return nil, claimRes.Error
	}
	if claimRes.RowsAffected != 1 {
		var latest models.PaymentTransaction
		if err := s.db.Where("payment_id = ?", pid).First(&latest).Error; err == nil && latest.NPDReceiptUUID != "" {
			return &NPDIssueResult{
				Status:    "already_issued",
				PaymentID: pid,
				UUID:      latest.NPDReceiptUUID,
				PrintURL:  latest.NPDReceiptURL,
			}, nil
		}
		return &NPDIssueResult{Status: "claimed_by_another", PaymentID: pid}, nil
	}

	serviceName := NPDServiceNameForTier(pay.Tier)
	opTime := pay.CreatedAt
	if pay.ConfirmedAt != nil && !pay.ConfirmedAt.IsZero() {
		opTime = *pay.ConfirmedAt
	}

	incomeRes, err := s.client.CreateIncome(ctx, IncomeRequest{
		Name:          serviceName,
		AmountRub:     pay.Amount,
		OperationTime: opTime,
		Quantity:      1,
	})
	if err != nil {
		isTimeout := isTimeoutError(err)
		errMsg := truncateRunes(err.Error(), 500)
		storedErr := errMsg
		if isTimeout {
			storedErr = truncateRunes("TIMEOUT_UNCERTAIN: "+errMsg, 500)
		}
		failNow := time.Now()
		_ = s.db.Model(&models.PaymentTransaction{}).
			Where("payment_id = ? AND npd_receipt_uuid = ''", pid).
			Updates(map[string]any{
				"npd_receipt_status": "failed",
				"npd_receipt_error":  storedErr,
				"npd_receipt_at":     &failNow,
				"updated_at":         failNow,
			}).Error

		log.Printf("[NPD] Failed to issue receipt for payment %s: %s", pid, storedErr)
		if notifyAdmin {
			s.alertAdmin(fmt.Sprintf(
				"⚠️ <b>Мой налог: ошибка чека</b>\n"+
					"Платёж: <code>%s</code> · <b>%.2f ₽</b>\n"+
					"Причина: <code>%s</code>\n"+
					"<i>Проверьте статус в /admin или повторите выдачу.</i>",
				html.EscapeString(pid), pay.Amount, html.EscapeString(truncateRunes(storedErr, 200)),
			))
		}
		res := &NPDIssueResult{
			Status:           "failed",
			PaymentID:        pid,
			Error:            storedErr,
			UncertainTimeout: isTimeout,
		}
		if isTimeout {
			return res, fmt.Errorf("%w: %s", ErrNPDTimeoutUncertain, errMsg)
		}
		return res, err
	}

	issuedAt := time.Now()
	log.Printf("[NPD] FNS receipt approved: payment=%s uuid=%s url=%s", pid, incomeRes.UUID, incomeRes.PrintURL)

	// Persist on payment_transactions
	_ = s.db.Model(&models.PaymentTransaction{}).
		Where("payment_id = ?", pid).
		Updates(map[string]any{
			"npd_receipt_uuid":   incomeRes.UUID,
			"npd_receipt_url":    incomeRes.PrintURL,
			"npd_receipt_status": "issued",
			"npd_receipt_error":  "",
			"npd_receipt_at":     &issuedAt,
			"updated_at":         issuedAt,
		}).Error

	// Update user's fiscal receipt status so /admin StudentsTable immediately shows "Чек выписан" + link
	var userID uint
	if pay.TelegramID > 0 {
		var user models.User
		if err := s.db.Where("telegram_id = ?", pay.TelegramID).First(&user).Error; err == nil {
			userID = user.ID
			_ = s.db.Model(&models.User{}).Where("id = ?", user.ID).Updates(map[string]any{
				"receipt_issued":    true,
				"receipt_issued_at": &issuedAt,
				"receipt_url":       incomeRes.PrintURL,
				"receipt_number":    incomeRes.UUID,
				"updated_at":        issuedAt,
			}).Error
		}
	}

	// Deliver receipt to student in Telegram
	sentToBot := false
	if notifyStudent && pay.TelegramID > 0 && s.sendFiscalReceipt != nil {
		if sendErr := s.sendFiscalReceipt(pay.TelegramID, pay.Tier, pay.Amount, incomeRes.PrintURL, incomeRes.UUID, serviceName); sendErr != nil {
			log.Printf("[NPD] Receipt %s issued, but Telegram delivery to %d failed: %v", incomeRes.UUID, pay.TelegramID, sendErr)
		} else {
			sentToBot = true
		}
	}

	// Write audit log row in fiscal_receipts
	fiscal := models.FiscalReceipt{
		UserID:        userID,
		TelegramID:    pay.TelegramID,
		PaymentID:     pid,
		Amount:        pay.Amount,
		Tier:          pay.Tier,
		ReceiptURL:    incomeRes.PrintURL,
		ReceiptNumber: incomeRes.UUID,
		ServiceName:   serviceName,
		Source:        "auto_npd",
		Status:        "issued",
		SentToBot:     sentToBot,
		CreatedAt:     issuedAt,
	}
	if sentToBot {
		fiscal.SentAt = &issuedAt
	}
	_ = s.db.Create(&fiscal).Error

	// Notify curator/admin in Telegram
	if notifyAdmin {
		studentLabel := fmt.Sprintf("ID %d", pay.TelegramID)
		if pay.Username != "" {
			studentLabel = fmt.Sprintf("@%s (%s)", html.EscapeString(pay.Username), studentLabel)
		}
		deliveryBadge := "отправлен ученику в Telegram"
		if !sentToBot && pay.TelegramID > 0 {
			deliveryBadge = "не удалось отправить в Telegram (бот недоступен/заблокирован)"
		} else if pay.TelegramID == 0 {
			deliveryBadge = "без Telegram ID"
		}
		s.alertAdmin(fmt.Sprintf(
			"🧾 <b>Чек «Мой налог» пробит автоматически</b>\n"+
				"👤 <b>Студент:</b> %s\n"+
				"💰 <b>Сумма:</b> %.2f ₽ · <b>%s</b>\n"+
				"🆔 <b>Платёж:</b> <code>%s</code>\n"+
				"🔗 <b>Чек ФНС:</b> <a href=\"%s\">%s</a>\n"+
				"📬 <i>%s</i>",
			studentLabel,
			pay.Amount,
			html.EscapeString(pay.Tier),
			html.EscapeString(pid),
			html.EscapeString(incomeRes.PrintURL),
			html.EscapeString(incomeRes.UUID),
			deliveryBadge,
		))
	}

	return &NPDIssueResult{
		Status:    "issued",
		PaymentID: pid,
		UUID:      incomeRes.UUID,
		PrintURL:  incomeRes.PrintURL,
	}, nil
}

// IssueDirect issues a receipt in FNS directly (used by admin IssueReceipt when no manual URL is given).
func (s *NPDReceiptService) IssueDirect(ctx context.Context, amount float64, tier string, serviceName string) (*IncomeResult, error) {
	if !s.Configured() {
		return nil, &MoyNalogError{Message: "Мой налог (НПД) не настроен (NPD_INN / NPD_PASSWORD)"}
	}
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = NPDServiceNameForTier(tier)
	}
	return s.client.CreateIncome(ctx, IncomeRequest{
		Name:          name,
		AmountRub:     amount,
		OperationTime: time.Now(),
		Quantity:      1,
	})
}

// CancelForPayment cancels an issued FNS receipt for a payment (e.g. refund or error).
func (s *NPDReceiptService) CancelForPayment(ctx context.Context, paymentID string, reason string, notifyAdmin bool) (*NPDCancelResult, error) {
	pid := strings.TrimSpace(paymentID)
	if s == nil || s.db == nil || pid == "" {
		return &NPDCancelResult{Status: "not_found", PaymentID: pid}, nil
	}

	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()

	var pay models.PaymentTransaction
	if err := s.db.Where("payment_id = ?", pid).First(&pay).Error; err != nil {
		return &NPDCancelResult{Status: "not_found", PaymentID: pid}, nil
	}

	uuidVal := strings.TrimSpace(pay.NPDReceiptUUID)
	if uuidVal == "" {
		return &NPDCancelResult{Status: "skipped", Reason: "no_receipt_uuid", PaymentID: pid}, nil
	}
	if pay.NPDReceiptStatus == "canceled" {
		return &NPDCancelResult{Status: "already_canceled", PaymentID: pid, UUID: uuidVal}, nil
	}
	if !s.Configured() {
		return &NPDCancelResult{Status: "unconfigured", PaymentID: pid, UUID: uuidVal}, nil
	}

	cleanReason := reason
	if cleanReason != CancelReasonRefund && cleanReason != CancelReasonMistake {
		cleanReason = CancelReasonRefund
	}

	if _, err := s.client.CancelReceipt(ctx, uuidVal, cleanReason, time.Now()); err != nil {
		errMsg := truncateRunes(err.Error(), 500)
		log.Printf("[NPD] Failed to cancel receipt %s for payment %s: %s", uuidVal, pid, errMsg)
		if notifyAdmin {
			s.alertAdmin(fmt.Sprintf(
				"⚠️ <b>Мой налог: не удалось аннулировать чек</b>\n"+
					"Чек: <code>%s</code> · Платёж: <code>%s</code>\n"+
					"Причина: <code>%s</code>",
				html.EscapeString(uuidVal), html.EscapeString(pid), html.EscapeString(truncateRunes(errMsg, 200)),
			))
		}
		return &NPDCancelResult{Status: "failed", PaymentID: pid, UUID: uuidVal, Error: errMsg}, err
	}

	now := time.Now()
	_ = s.db.Model(&models.PaymentTransaction{}).
		Where("payment_id = ?", pid).
		Updates(map[string]any{
			"npd_receipt_status": "canceled",
			"npd_receipt_error":  "",
			"npd_receipt_at":     &now,
			"updated_at":         now,
		}).Error
	_ = s.db.Model(&models.FiscalReceipt{}).
		Where("payment_id = ? OR receipt_number = ?", pid, uuidVal).
		Update("status", "canceled").Error

	if notifyAdmin {
		s.alertAdmin(fmt.Sprintf(
			"↩ <b>Чек «Мой налог» аннулирован</b> (%s)\n"+
				"Чек: <code>%s</code> · <b>%.2f ₽</b>",
			html.EscapeString(cleanReason), html.EscapeString(uuidVal), pay.Amount,
		))
	}

	return &NPDCancelResult{Status: "canceled", PaymentID: pid, UUID: uuidVal}, nil
}

// SyncPending retries issuing FNS receipts for all succeeded post-migration payments missing a receipt.
func (s *NPDReceiptService) SyncPending(ctx context.Context, limit int, notifyStudent bool, notifyAdmin bool) *NPDSyncResult {
	if !s.Configured() || s.db == nil {
		return &NPDSyncResult{Configured: false}
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	staleBefore := time.Now().Add(-s.staleClaimAfter)
	var pending []models.PaymentTransaction
	s.db.Where("status = 'SUCCESS' AND amount > 0 AND npd_receipt_uuid = ''").
		Where("(currency = '' OR UPPER(currency) = 'RUB')").
		Where("(npd_receipt_status IN ('', 'failed') OR (npd_receipt_status = 'pending' AND (npd_receipt_at IS NULL OR npd_receipt_at < ?)))", staleBefore).
		Order("created_at ASC").
		Limit(limit).
		Find(&pending)

	out := &NPDSyncResult{
		Configured: true,
		Processed:  len(pending),
		Results:    make([]NPDIssueResult, 0, len(pending)),
	}
	for _, pay := range pending {
		res, _ := s.IssueForPayment(ctx, pay.PaymentID, notifyStudent, notifyAdmin)
		if res == nil {
			continue
		}
		out.Results = append(out.Results, *res)
		switch res.Status {
		case "issued", "already_issued":
			out.Issued++
		case "failed":
			out.Failed++
		default:
			out.Skipped++
		}
	}
	return out
}

// GetStatus returns current NPD configuration status and receipt statistics.
func (s *NPDReceiptService) GetStatus(ctx context.Context) NPDStatusResponse {
	resp := NPDStatusResponse{
		Configured:  s.Configured(),
		PaymentType: "CASH",
	}
	if s != nil && s.client != nil {
		resp.INNMasked = MaskINN(s.client.INN())
		resp.PaymentType = s.client.PaymentType()
	}
	if s == nil || s.db == nil {
		return resp
	}

	staleBefore := time.Now().Add(-s.staleClaimAfter)
	s.db.Model(&models.PaymentTransaction{}).Where("npd_receipt_status = 'issued'").Count(&resp.Stats.Issued)
	s.db.Model(&models.PaymentTransaction{}).Where("npd_receipt_status = 'failed'").Count(&resp.Stats.Failed)
	s.db.Model(&models.PaymentTransaction{}).Where("npd_receipt_status = 'canceled'").Count(&resp.Stats.Canceled)
	s.db.Model(&models.PaymentTransaction{}).Where("npd_receipt_status = 'legacy'").Count(&resp.Stats.Legacy)
	s.db.Model(&models.PaymentTransaction{}).
		Where("status = 'SUCCESS' AND amount > 0 AND npd_receipt_uuid = ''").
		Where("(npd_receipt_status IN ('', 'failed') OR (npd_receipt_status = 'pending' AND (npd_receipt_at IS NULL OR npd_receipt_at < ?)))", staleBefore).
		Count(&resp.Stats.PendingMissing)

	return resp
}

func (s *NPDReceiptService) alertAdmin(message string) {
	if s == nil || s.notifyAdmin == nil || s.cfg == nil || s.cfg.AdminTelegramID == 0 {
		return
	}
	_ = s.notifyAdmin(s.cfg.AdminTelegramID, message)
}
