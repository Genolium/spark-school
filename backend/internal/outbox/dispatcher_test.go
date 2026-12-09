package outbox

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/spark-school/backend/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestOutbox_ProcessSingleEvent_NotificationSuccess(t *testing.T) {
	var sentID int64
	var sentMsg string

	dispatcher := NewDispatcher(nil, func(tgID int64, msg string) error {
		sentID = tgID
		sentMsg = msg
		return nil
	}, nil)

	payloadBytes, _ := json.Marshal(TelegramNotificationPayload{
		TelegramID: 123456789,
		Message:    "Hello Student!",
	})

	event := models.OutboxEvent{
		ID:         1,
		EventType:  "telegram_notification",
		Payload:    string(payloadBytes),
		Status:     "pending",
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}

	dispatcher.processSingleEvent(event)

	if sentID != 123456789 {
		t.Errorf("expected sentID 123456789, got %d", sentID)
	}
	if sentMsg != "Hello Student!" {
		t.Errorf("expected 'Hello Student!', got %q", sentMsg)
	}
}

func TestOutbox_ProcessSingleEvent_AdminCardSuccess(t *testing.T) {
	var sentAdminID int64
	var sentAlert AdminAlertPayload

	dispatcher := NewDispatcher(nil, nil, func(adminID int64, payload AdminAlertPayload) error {
		sentAdminID = adminID
		sentAlert = payload
		return nil
	})

	alert := AdminAlertPayload{
		AdminTelegramID: 987654321,
		ReceiptID:       42,
		StudentName:     "Ivan",
		Username:        "ivan_tg",
		Amount:          6900.0,
		Tier:            "accelerator",
	}
	payloadBytes, _ := json.Marshal(alert)

	event := models.OutboxEvent{
		ID:         2,
		EventType:  "admin_receipt_card",
		Payload:    string(payloadBytes),
		Status:     "pending",
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}

	dispatcher.processSingleEvent(event)

	if sentAdminID != 987654321 {
		t.Errorf("expected adminID 987654321, got %d", sentAdminID)
	}
	if sentAlert.ReceiptID != 42 || sentAlert.Amount != 6900.0 {
		t.Errorf("unexpected payload: %+v", sentAlert)
	}
}

func TestOutbox_PermanentChatNotFoundIsIgnored(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:outbox_permanent?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.OutboxEvent{}); err != nil {
		t.Fatal(err)
	}

	dispatcher := NewDispatcher(db, func(tgID int64, msg string) error {
		return errors.New(`telego: sendMessage(): api: 400 "Bad Request: chat not found"`)
	}, nil)

	payloadBytes, _ := json.Marshal(TelegramNotificationPayload{
		TelegramID: 876975569,
		Message:    "Access granted",
	})
	event := models.OutboxEvent{
		EventType:  "telegram_notification",
		Payload:    string(payloadBytes),
		Status:     "pending",
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}
	if err := db.Create(&event).Error; err != nil {
		t.Fatal(err)
	}

	dispatcher.processSingleEvent(event)

	var reloaded models.OutboxEvent
	if err := db.First(&reloaded, event.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != "ignored" {
		t.Fatalf("permanent chat-not-found must be ignored, got %q", reloaded.Status)
	}
}

func TestOutbox_ProcessSingleEvent_HandlesError(t *testing.T) {
	callCount := 0
	dispatcher := NewDispatcher(nil, func(tgID int64, msg string) error {
		callCount++
		return errors.New("simulated network timeout")
	}, nil)

	payloadBytes, _ := json.Marshal(TelegramNotificationPayload{
		TelegramID: 555,
		Message:    "Retry me",
	})

	event := models.OutboxEvent{
		ID:         3,
		EventType:  "telegram_notification",
		Payload:    string(payloadBytes),
		Status:     "pending",
		RetryCount: 0,
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}

	dispatcher.processSingleEvent(event)

	if callCount != 1 {
		t.Errorf("expected notification function to be called once, got %d", callCount)
	}
}

func TestOutbox_NPDReceiptSuccessAndUncertainOutcomeNoRetry(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:outbox_npd?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.OutboxEvent{}); err != nil {
		t.Fatal(err)
	}

	var gotPaymentID string
	dispatcher := NewDispatcher(db, nil, nil)
	dispatcher.SetNPDReceiptHandler(func(p NPDReceiptPayload) error {
		gotPaymentID = p.PaymentID
		if p.PaymentID == "PAY_TIMEOUT" {
			return errors.New("FNS /income timeout — uncertain outcome")
		}
		return nil
	})

	// 1. Happy path
	okBytes, _ := json.Marshal(NPDReceiptPayload{PaymentID: "PAY_OK"})
	okEvent := models.OutboxEvent{
		EventType:  "npd_receipt",
		Payload:    string(okBytes),
		Status:     "pending",
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}
	if err := db.Create(&okEvent).Error; err != nil {
		t.Fatal(err)
	}
	dispatcher.processSingleEvent(okEvent)
	if gotPaymentID != "PAY_OK" {
		t.Fatalf("expected handler called with PAY_OK, got %q", gotPaymentID)
	}
	var reloadedOK models.OutboxEvent
	db.First(&reloadedOK, okEvent.ID)
	if reloadedOK.Status != "completed" {
		t.Fatalf("expected status 'completed', got %q", reloadedOK.Status)
	}

	// 2. Uncertain timeout must immediately become failed (retry_count == max_retries, never auto-retried)
	timeoutBytes, _ := json.Marshal(NPDReceiptPayload{PaymentID: "PAY_TIMEOUT"})
	timeoutEvent := models.OutboxEvent{
		EventType:  "npd_receipt",
		Payload:    string(timeoutBytes),
		Status:     "pending",
		MaxRetries: 5,
		CreatedAt:  time.Now(),
	}
	if err := db.Create(&timeoutEvent).Error; err != nil {
		t.Fatal(err)
	}
	dispatcher.processSingleEvent(timeoutEvent)
	var reloadedTimeout models.OutboxEvent
	db.First(&reloadedTimeout, timeoutEvent.ID)
	if reloadedTimeout.Status != "failed" || reloadedTimeout.RetryCount != timeoutEvent.MaxRetries {
		t.Fatalf("uncertain FNS timeout must move directly to 'failed' with exhausted retries, got status=%q retry=%d", reloadedTimeout.Status, reloadedTimeout.RetryCount)
	}
}
