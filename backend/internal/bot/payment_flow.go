package bot

import (
	"fmt"
	"log"
	"math"
	"strings"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"
	"github.com/spark-school/backend/internal/models"
	"github.com/spark-school/backend/internal/money"
)

// discountedPrice rounds the discount the same way the backend does, so the
// amount in Telegram matches the amount on the site to the ruble.
func discountedPrice(base, pct int) int {
	if pct <= 0 {
		return base
	}
	return int(math.Round(float64(base) * (1 - float64(pct)/100)))
}

// pricingForSession returns the admin prices. The accelerator price experiment
// is retired, so sessions saved with PriceExperiment "lower" are not discounted.
func (s *BotService) pricingForSession(_ *UserSession) models.CoursePricing {
	return s.getPricing()
}

func enabledTierTitles(pricing models.CoursePricing) []string {
	titles := make([]string, 0, 4)
	for _, tier := range []string{"basic", "basic_feedback", "accelerator", "vip"} {
		if pricing.TierEnabled(tier) {
			titles = append(titles, tierDisplay(tier))
		}
	}
	return titles
}

func (s *BotService) sendTierUnavailable(chatID telego.ChatID, tier string, pricing models.CoursePricing) {
	if s.bot == nil {
		return
	}
	session := s.getSession(chatID.ID)
	session.SelectedTier = ""
	titles := enabledTierTitles(pricing)
	if len(titles) == 0 {
		s.sendSalesPaused(chatID)
		return
	}
	text := fmt.Sprintf("❌ <b>Покупка тарифа «%s» временно приостановлена.</b>\n\nДоступны: <b>%s</b>.",
		tierDisplay(tier), strings.Join(titles, ", "))
	rows := [][]telego.InlineKeyboardButton{
		{tu.InlineKeyboardButton("💳 К доступным тарифам").WithCallbackData("action_payment")},
		{tu.InlineKeyboardButton("💬 Написать Илю").WithURL("https://t.me/ilyan_vas")},
		{tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu")},
	}
	_, _ = s.bot.SendMessage(tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(tu.InlineKeyboard(rows...)))
}

func (s *BotService) sendSalesPaused(chatID telego.ChatID) {
	if s.bot == nil {
		return
	}
	text := `⏸ <b>Продажи закрыты до старта второго этапа.</b>

Доступ у уже оплативших участников сохраняется полностью. Апгрейд текущего тарифа также доступен в разделе «Мой статус».

Напишите Илю — он запишет в лист ожидания второго этапа: @ilyan_vas`
	rows := [][]telego.InlineKeyboardButton{
		{tu.InlineKeyboardButton("💬 Написать Илю").WithURL("https://t.me/ilyan_vas")},
		{tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu")},
	}
	_, _ = s.bot.SendMessage(tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(tu.InlineKeyboard(rows...)))
}

// promoForSession returns the active promo attached to the session, if any.
func (s *BotService) promoForSession(session *UserSession) *models.PromoCode {
	if s.db == nil || session == nil {
		return nil
	}
	code := strings.ToUpper(strings.TrimSpace(session.PromoCode))
	if code == "" {
		return nil
	}
	var promo models.PromoCode
	if err := s.db.Where("UPPER(code) = ? AND is_active = true", code).First(&promo).Error; err != nil {
		return nil
	}
	return &promo
}

// sessionDiscountForTier returns the discount that actually applies to a tier.
func (s *BotService) sessionDiscountForTier(session *UserSession, tier string) int {
	if strings.ToLower(strings.TrimSpace(tier)) == "basic_feedback" {
		return 0
	}
	promo := s.promoForSession(session)
	if promo == nil || !promo.AppliesToTier(tier) {
		return 0
	}
	pct := promo.DiscountPercent
	if pct <= 0 {
		pct = 5
	}
	return pct
}

func promoAllowedTiersLabel(promo *models.PromoCode, pricing ...models.CoursePricing) string {
	if promo == nil || strings.TrimSpace(promo.ApplicableTiers) == "" {
		return "все тарифы"
	}
	names := map[string]string{"basic": "Базовый", "accelerator": "Акселератор", "vip": "VIP"}
	parts := make([]string, 0, 3)
	for _, tier := range strings.Split(promo.ApplicableTiers, ",") {
		if len(pricing) > 0 && !pricing[0].TierEnabled(tier) {
			continue
		}
		if name, ok := names[models.NormalizePromoTier(tier)]; ok {
			parts = append(parts, name)
		}
	}
	if len(parts) == 0 {
		return "нет доступных тарифов"
	}
	return strings.Join(parts, ", ")
}

func (s *BotService) sendPaymentDetails(chatID telego.ChatID, from *telego.User, withPromo bool) {
	if s.bot == nil {
		return
	}

	session := s.getSession(chatID.ID)
	session.State = StateWaitingReceipt

	if from != nil {
		s.RegisterOrUpdateDripLead(chatID.ID, from.Username, from.FirstName, 0)
	}

	var text string
	var keyboard *telego.InlineKeyboardMarkup

	pricing := s.pricingForSession(session)
	if session.SelectedTier != "" && !pricing.TierEnabled(session.SelectedTier) {
		s.sendTierUnavailable(chatID, session.SelectedTier, pricing)
		return
	}
	if pricing.FirstEnabledTier() == "" {
		s.sendSalesPaused(chatID)
		return
	}
	text, keyboard = s.paymentDetailsContent(session, pricing, withPromo)

	targetMedia := MediaBuyCourse
	if withPromo || session.DiscountPct > 0 {
		targetMedia = MediaPromoApplied
	}

	photoFile := s.ResolvePhotoFile(targetMedia)
	photoMsg := tu.Photo(chatID, photoFile).
		WithCaption(text).
		WithParseMode(telego.ModeHTML).
		WithReplyMarkup(keyboard)

	sentMsg, err := s.bot.SendPhoto(photoMsg)
	if err == nil && sentMsg != nil {
		s.CacheSentPhoto(targetMedia, sentMsg)
	} else if err != nil {
		log.Printf("[Bot Error] sendPaymentDetails SendPhoto failed: %v. Sending fallback...", err)
		cleanText := StripTgEmoji(text)
		m := tu.Message(chatID, cleanText).WithParseMode(telego.ModeHTML).WithReplyMarkup(keyboard)
		if _, textErr := s.bot.SendMessage(m); textErr != nil {
			plainMsg := tu.Message(chatID, cleanText).WithReplyMarkup(keyboard)
			_, _ = s.bot.SendMessage(plainMsg)
		}
	}
}

// paymentDetailsContent renders the tariff message and keyboard for the
// current session. Extracted from sendPaymentDetails so promo prices can be
// tested without a live Telegram connection.
func (s *BotService) paymentDetailsContent(session *UserSession, pricing models.CoursePricing, withPromo bool) (string, *telego.InlineKeyboardMarkup) {
	var text string
	var keyboard *telego.InlineKeyboardMarkup

	sparkle := TgEmoji(EmojiStarGreen, "✨")
	clipGreen := TgEmoji(EmojiPaperclipGreen, "📎")

	num1 := TgEmoji(EmojiNum1, "1️⃣")
	num2 := TgEmoji(EmojiNum2, "2️⃣")
	num3 := TgEmoji(EmojiNum3, "3️⃣")
	paperclip := TgEmoji(EmojiPaperclip, "📎")

	basicBase := int(pricing.BasicPrice)
	basicFeedbackBase := int(pricing.BasicFeedbackPrice)
	if basicFeedbackBase <= 0 {
		basicFeedbackBase = 5000
	}
	accBase := int(pricing.AcceleratorPrice)
	vipBase := int(pricing.VIPPrice)
	bankName := pricing.BankName
	if strings.TrimSpace(bankName) == "" {
		bankName = "БСПБ (Банк «Санкт-Петербург»)"
	}

	promo := s.promoForSession(session)
	basePct := session.DiscountPct
	if basePct <= 0 {
		basePct = 5
	}
	if promo != nil && promo.DiscountPercent > 0 {
		basePct = promo.DiscountPercent
	}
	priceFor := func(tier string, base int) (int, int) {
		if tier == "basic_feedback" {
			return base, 0
		}
		pct := basePct
		if promo != nil && !promo.AppliesToTier(tier) {
			pct = 0
		}
		if pct <= 0 {
			return base, 0
		}
		return discountedPrice(base, pct), pct
	}
	discountNote := func(pct, base, price int) string {
		if pct <= 0 {
			return " <i>(промокод на этот тариф не действует)</i>"
		}
		return fmt.Sprintf(" (скидка %s ₽)", formatPriceRub(base-price))
	}

	basicBasePayable := money.GrossUpNPDTaxInt(basicBase)
	basicFeedbackPayable := money.GrossUpNPDTaxInt(basicFeedbackBase)
	accBasePayable := money.GrossUpNPDTaxInt(accBase)
	vipBasePayable := money.GrossUpNPDTaxInt(vipBase)

	basicNet, basicPct := priceFor("basic", basicBase)
	accNet, accPct := priceFor("accelerator", accBase)
	vipNet, vipPct := priceFor("vip", vipBase)

	basicPrice := money.GrossUpNPDTaxInt(basicNet)
	accPrice := money.GrossUpNPDTaxInt(accNet)
	vipPrice := money.GrossUpNPDTaxInt(vipNet)

	tariffLines := func(discounted bool) []string {
		lines := make([]string, 0, 4)
		if pricing.TierEnabled("basic") {
			if discounted {
				lines = append(lines, fmt.Sprintf("%s <b>Базовый:</b> <b>%s ₽</b>%s <i>[без обратной связи]</i>",
					num1, formatPriceRub(basicPrice), discountNote(basicPct, basicBasePayable, basicPrice)))
			} else {
				basicPromoPrice := money.GrossUpNPDTaxInt(discountedPrice(basicBase, 5))
				lines = append(lines, fmt.Sprintf("%s <b>Базовый:</b> %s ₽ (по промокоду: <b>%s ₽</b>) <i>[без обратной связи]</i>",
					num1, formatPriceRub(basicBasePayable), formatPriceRub(basicPromoPrice)))
			}
		}
		if pricing.TierEnabled("accelerator") {
			if discounted {
				lines = append(lines, fmt.Sprintf("%s <b>Акселератор [Хит]:</b> <b>%s ₽</b>%s",
					num2, formatPriceRub(accPrice), discountNote(accPct, accBasePayable, accPrice)))
			} else {
				accPromoPrice := money.GrossUpNPDTaxInt(discountedPrice(accBase, 5))
				lines = append(lines, fmt.Sprintf("%s <b>Акселератор [Хит]:</b> %s ₽ (по промокоду: <b>%s ₽</b>)",
					num2, formatPriceRub(accBasePayable), formatPriceRub(accPromoPrice)))
			}
		}
		if pricing.TierEnabled("vip") {
			if discounted {
				lines = append(lines, fmt.Sprintf("%s <b>VIP:</b> <b>%s ₽</b>%s",
					num3, formatPriceRub(vipPrice), discountNote(vipPct, vipBasePayable, vipPrice)))
			} else {
				vipPromoPrice := money.GrossUpNPDTaxInt(discountedPrice(vipBase, 5))
				lines = append(lines, fmt.Sprintf("%s <b>VIP:</b> %s ₽ (по промокоду: <b>%s ₽</b>) <i>[Строго ограниченное количество мест]</i>",
					num3, formatPriceRub(vipBasePayable), formatPriceRub(vipPromoPrice)))
			}
		}
		if pricing.TierEnabled("basic_feedback") {
			lines = append(lines, fmt.Sprintf("✨ <b>Базовый + 1 раунд ОС:</b> <b>%s ₽</b> <i>[отдельная услуга, фиксированная цена]</i>",
				formatPriceRub(basicFeedbackPayable)))
		}
		return lines
	}

	if withPromo || session.DiscountPct > 0 {
		text = fmt.Sprintf(`%s <b>Промокод успешно активирован! Скидка %d%%</b>

<b>Стоимость со скидкой %d%%:</b>
%s

<i>Промокод действует на: %s. Цены указаны с учётом налога НПД 4%% (официальный чек ФНС).</i>

🏛 <b>Прямой перевод по СБП (0%% без комиссии):</b>
• Банк: <b>%s</b>
• Номер телефона: <code>+7 981 163-36-91</code>
• Получатель: <b>Васюнин Илья Олегович</b>
• Назначение платежа: <code>SPARK ПРОМО [Тариф]</code>

%s <b>Как получить доступ:</b>
1. Выберите тариф кнопкой ниже или переведите нужную сумму по СБП.
2. <b>Отправьте скриншот чека прямо сюда в чат!</b>
3. Бот проверит чек и сразу выдаст вам одноразовую ссылку в закрытый канал потока.`,
			sparkle, basePct, basePct, strings.Join(tariffLines(true), "\n"),
			promoAllowedTiersLabel(promo, pricing), bankName, clipGreen)
		keyboard = PromoAppliedKeyboard(
			map[string]int{"basic": basicPrice, "basic_feedback": basicFeedbackPayable, "accelerator": accPrice, "vip": vipPrice},
			map[string]bool{"basic": basicPct > 0, "basic_feedback": false, "accelerator": accPct > 0, "vip": vipPct > 0},
			pricing,
		)
	} else {
		text = fmt.Sprintf(`%s <b>Бронирование места в проекте «так называемый SPARK»</b>

<b>Тарифы участия:</b>
%s

<i>Все цены указаны с учётом налога НПД 4%% — после оплаты бот автоматически пришлёт официальный чек ФНС.</i>

🏛 <b>Оплата через СБП (0%% без комиссии):</b>
• Банк: <b>%s</b>
• Номер телефона: <code>+7 981 163-36-91</code>
• Получатель: <b>Васюнин Илья Олегович</b>
• Назначение: <code>SPARK [Тариф]</code>

%s <b>Как получить доступ:</b>
1. Выберите тариф кнопкой ниже или сделайте перевод по номеру телефона через СБП.
2. <b>Отправьте скриншот чека прямо сюда в чат бота!</b>
3. Бот зафиксирует платёж и сразу выдаст вам персональную ссылку в закрытый канал потока.`,
			sparkle, strings.Join(tariffLines(false), "\n"), bankName, paperclip)
		keyboard = PaymentKeyboard(pricing)
	}

	return text, keyboard
}

func (s *BotService) handleSbpPayment(chatID telego.ChatID, from *telego.User, tier string) {
	session := s.getSession(chatID.ID)
	pricing := s.pricingForSession(session)
	if !pricing.TierEnabled(tier) {
		s.sendTierUnavailable(chatID, tier, pricing)
		return
	}
	session.State = StateWaitingReceipt
	session.SelectedTier = tier

	if s.bot == nil {
		return
	}

	hasPromo := session.DiscountPct > 0 || session.PromoCode != ""

	tierTitle := "Акселератор"
	basePrice := int(pricing.AcceleratorPrice)
	if tier == "basic" {
		tierTitle = "Базовый"
		basePrice = int(pricing.BasicPrice)
	} else if tier == "basic_feedback" {
		tierTitle = "Базовый + 1 раунд ОС"
		basePrice = int(pricing.BasicFeedbackPrice)
		if basePrice <= 0 {
			basePrice = 5000
		}
	} else if tier == "vip" {
		tierTitle = "VIP"
		basePrice = int(pricing.VIPPrice)
	}

	netPrice := basePrice
	discountText := ""
	pct := s.sessionDiscountForTier(session, tier)
	if tier != "basic_feedback" && pct == 0 && session.PromoCode == "" && session.DiscountPct > 0 {
		// Legacy sessions can carry a discount percentage without the code.
		pct = session.DiscountPct
	}
	if pct > 0 {
		netPrice = discountedPrice(basePrice, pct)
		discountText = fmt.Sprintf(" (скидка %d%% по промокоду <code>%s</code>)", pct, session.PromoCode)
	} else if hasPromo {
		if tier == "basic_feedback" {
			discountText = " <i>(фиксированная цена, промокоды на эту услугу не действуют)</i>"
		} else {
			discountText = " <i>(промокод на этот тариф не действует)</i>"
		}
	}
	price := money.GrossUpNPDTaxInt(netPrice)
	taxPart := price - netPrice

	bankName := pricing.BankName
	if strings.TrimSpace(bankName) == "" {
		bankName = "БСПБ (Банк «Санкт-Петербург»)"
	}

	offerCondition := "услуга считается оказанной в полном объёме в момент предоставления доступа к закрытому каналу и материалам курса"
	if tier == "accelerator" || tier == "vip" || tier == "basic_feedback" {
		offerCondition = "услуга считается оказанной при добавлении в закрытый канал и одном раунде обратной связи"
	}

	sbpText := fmt.Sprintf(`🏛 <b>Оплата тарифа «%s» через СБП (0%% без комиссии)</b>

💰 <b>Сумма к переводу: %s ₽</b>%s
<i>Включая налог НПД 4%% (%s ₽ + %s ₽) — официальный чек ФНС придёт в этот чат автоматически.</i>

<b>Реквизиты для перевода:</b>
• Банк: <b>%s</b>
• Номер телефона: <code>+7 981 163-36-91</code>
• Получатель: <b>Васюнин Илья Олегович</b>
• Назначение платежа: <code>SPARK %s</code>

📎 <b>Как получить доступ:</b>
1. Совершите перевод по номеру телефона через СБП в вашем банковском приложении.
2. <b>Отправьте скриншот чека прямо в этот чат бота!</b>
3. Бот проверит чек и сразу выдаст вам персональную ссылку в закрытый канал потока.

ℹ️ <i>Оплачивая участие, вы соглашаетесь с условиями <a href="https://so-called-spark.ru/offer">Публичной оферты</a> (%s) и <a href="https://so-called-spark.ru/privacy">Политики конфиденциальности</a>.</i>

<i>При любых вопросах вы всегда можете написать так называемому Илю (@ilyan_vas).</i>`, tierTitle, formatPriceRub(price), discountText, formatPriceRub(netPrice), formatPriceRub(taxPart), bankName, strings.ToUpper(tier), offerCondition)

	kb := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("📄 Оферта").WithURL("https://so-called-spark.ru/offer"),
			tu.InlineKeyboardButton("💬 Написать Илю").WithURL("https://t.me/ilyan_vas"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("⬅️ Назад к тарифам").WithCallbackData("action_payment"),
		),
	)

	s.recordOrderIntent(from, tier, float64(price), session.PromoCode, "telegram_sbp")

	m := tu.Message(chatID, sbpText).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
	if _, sendErr := s.bot.SendMessage(m); sendErr != nil {
		cleanMsg := tu.Message(chatID, StripTgEmoji(sbpText)).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
		_, _ = s.bot.SendMessage(cleanMsg)
	}
}

func (s *BotService) handleYooKassaPayment(chatID telego.ChatID, from *telego.User, tier string) {
	s.handleSbpPayment(chatID, from, tier)
}

func (s *BotService) handleAuditUpsellPayment(chatID telego.ChatID, from *telego.User) {
	if !learningToolsEnabled {
		s.sendFeaturePaused(chatID, "Аудит эссе")
		return
	}
	auditNet := 1900
	auditPayable := money.GrossUpNPDTaxInt(auditNet)
	auditTax := auditPayable - auditNet

	session := s.getSession(chatID.ID)
	session.State = StateWaitingReceipt
	session.SelectedTier = "audit_essay"
	session.IsUpgrade = true
	session.UpgradeAmount = float64(auditPayable)
	session.UpgradeToTier = "audit_essay"

	if s.bot == nil {
		return
	}

	pricing := s.getPricing()
	bankName := pricing.BankName
	if strings.TrimSpace(bankName) == "" {
		bankName = "БСПБ (Банк «Санкт-Петербург»)"
	}

	s.recordOrderIntent(from, "audit_essay", float64(auditPayable), session.PromoCode, "telegram_sbp")

	text := fmt.Sprintf(`✍️ <b>Оплата текстового аудита эссе — %s ₽</b>

Вы получите подробный построчный аудит черновика вашего эссе на 500 слов с комментариями, правками структуры и формулировок от финалиста SPARK 2026.

💰 <b>Сумма к переводу: %s ₽</b>
<i>Включая налог НПД 4%% (%s ₽ + %s ₽) — официальный чек ФНС придёт в этот чат автоматически.</i>

<b>Реквизиты для перевода через СБП:</b>
• Банк: <b>%s</b>
• Номер телефона: <code>+7 981 163-36-91</code>
• Получатель: <b>Васюнин Илья Олегович</b>
• Назначение платежа: <code>АУДИТ ЭССЕ</code>

📎 <b>Как получить аудит:</b>
1. Совершите перевод <b>%s ₽</b> через СБП в вашем банке.
2. <b>Отправьте скриншот или PDF чека прямо в этот чат!</b>
3. Куратор проверит платёж и сразу подтвердит доступ к проверке черновика в Google Docs.

<i>Разбор с правками готовится в течение 24–48 часов после получения текста. По всем вопросам: @spark_prep_bot</i>`,
		formatPriceRub(auditPayable),
		formatPriceRub(auditPayable),
		formatPriceRub(auditNet),
		formatPriceRub(auditTax),
		bankName,
		formatPriceRub(auditPayable),
	)

	kb := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("💬 Задать вопрос так называемому Илю").WithURL("https://t.me/ilyan_vas"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu"),
		),
	)

	m := tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
	if _, sendErr := s.bot.SendMessage(m); sendErr != nil {
		cleanMsg := tu.Message(chatID, StripTgEmoji(text)).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
		_, _ = s.bot.SendMessage(cleanMsg)
	}
}

func (s *BotService) processPromoInput(chatID telego.ChatID, from *telego.User, rawCode string) {
	if s.bot == nil {
		return
	}

	code := strings.ToUpper(strings.TrimSpace(rawCode))
	session := s.sessions.Get(chatID.ID)

	// Validate promo code in DB
	var promo models.PromoCode
	err := s.db.Where("UPPER(code) = ? AND is_active = true", code).First(&promo).Error

	if err == nil && promo.ID != 0 {
		if session.SelectedTier != "" && !promo.AppliesToTier(session.SelectedTier) {
			session.State = StateDefault
			text := fmt.Sprintf(`❌ <b>Промокод <code>%s</code> не действует на тариф «%s».</b>

Он действует на: <b>%s</b>.

Выбери подходящий тариф или введи другой промокод.`, promo.Code, tierDisplay(session.SelectedTier), promoAllowedTiersLabel(&promo))
			keyboard := tu.InlineKeyboard(
				tu.InlineKeyboardRow(
					tu.InlineKeyboardButton("💳 К тарифам").WithCallbackData("action_payment"),
				),
				tu.InlineKeyboardRow(
					tu.InlineKeyboardButton("🎟 Ввести другой промокод").WithCallbackData("promo_enter"),
				),
			)
			m := tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(keyboard)
			_, _ = s.bot.SendMessage(m)
			return
		}
		session.PromoCode = promo.Code
		discount := promo.DiscountPercent
		if discount <= 0 {
			discount = 5
		}
		session.DiscountPct = discount
		session.State = StateWaitingReceipt

		if u := s.syncTelegramUser(from); u != nil {
			u.PromoCode = promo.Code
			s.db.Save(u)
		}

		s.sendPaymentDetails(chatID, from, true)
	} else {
		session.State = StateDefault
		text := `❌ <b>Промокод не найден или отключён.</b>

Проверь написание и отправь код ещё раз — или оплати без скидки.`
		keyboard := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("🎟 Ввести другой промокод").WithCallbackData("promo_enter"),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("💳 Оплатить без промокода").WithCallbackData("action_payment"),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu"),
			),
		)
		m := tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(keyboard)
		_, _ = s.bot.SendMessage(m)
	}
}

func (s *BotService) sendStatusMessage(chatID telego.ChatID, from *telego.User) {
	if s.bot == nil {
		return
	}

	var user models.User
	hasAccess := false
	if from != nil && s.db != nil {
		if err := s.db.Where("telegram_id = ?", from.ID).First(&user).Error; err == nil {
			hasAccess = user.HasAccess
		}
	}

	if hasAccess {
		inviteLink := s.cfg.TelegramInviteLink
		heart := TgEmoji(EmojiHeartSolidGreen, "💚")
		sun := TgEmoji(EmojiSunGreen, "☀️")

		tierTitle := tierDisplay(user.Tier)

		statusDetails := s.studentStatusDetails(&user)
		reply := fmt.Sprintf(`%s <b>Ваш доступ активен!</b>

🎓 Тариф: <b>%s</b>

%s Добро пожаловать в проект <b>«так называемый SPARK»</b>.
Ваша ссылка в закрытый канал потока:
%s%s`, heart, tierTitle, sun, inviteLink, statusDetails)

		btnChannel := tu.InlineKeyboardButton("Открыть закрытый канал 🚀").WithURL(inviteLink)
		rows := [][]telego.InlineKeyboardButton{
			{btnChannel},
		}
		if strings.ToLower(strings.TrimSpace(user.Tier)) != "vip" {
			rows = append(rows, []telego.InlineKeyboardButton{
				tu.InlineKeyboardButton("🚀 Апгрейд тарифа").WithCallbackData("action_upgrade"),
			})
		}
		kb := tu.InlineKeyboard(rows...)

		photoFile := s.ResolvePhotoFile(MediaStatusGranted)
		photoMsg := tu.Photo(chatID, photoFile).
			WithCaption(reply).
			WithParseMode(telego.ModeHTML).
			WithReplyMarkup(kb)

		sentMsg, err := s.bot.SendPhoto(photoMsg)
		if err == nil && sentMsg != nil {
			s.CacheSentPhoto(MediaStatusGranted, sentMsg)
		} else {
			m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
			_, _ = s.bot.SendMessage(m)
		}
		return
	}

	pricing := s.getPricing()
	reply := fmt.Sprintf(`ℹ️ <b>Статус доступа: Не активен</b>

У вас пока нет активного доступа к проекту <b>«так называемый SPARK»</b>.
Тарифы: <b>Акселератор</b> (%s ₽), <b>VIP</b> (%s ₽).

После подтверждения оплаты так называемый Иль предоставит персональную ссылку в закрытый канал.`, formatPriceRub(int(pricing.AcceleratorPrice)), formatPriceRub(int(pricing.VIPPrice)))
	btnTariff := tu.InlineKeyboardButton("Оформить тариф ➔").WithCallbackData("action_payment")
	btnCurator := tu.InlineKeyboardButton("Написать так называемому Илю").WithURL("https://t.me/ilyan_vas")
	m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(tu.InlineKeyboard(tu.InlineKeyboardRow(btnTariff), tu.InlineKeyboardRow(btnCurator)))
	_, _ = s.bot.SendMessage(m)
}

func (s *BotService) handleWithdraw(chatID telego.ChatID, from *telego.User) {
	balanceInfo := ""
	if from != nil && s.db != nil {
		var user models.User
		if err := s.db.Preload("AffiliateProfile").Where("telegram_id = ?", from.ID).First(&user).Error; err == nil && user.AffiliateProfile != nil {
			balanceInfo = fmt.Sprintf("\n\n💰 <b>Ваш партнёрский баланс:</b> %.0f ₽\nДоступно к выводу: %.0f ₽", user.AffiliateProfile.CurrentBalance, user.AffiliateProfile.CurrentBalance)
		}
	}

	reply := fmt.Sprintf(`💼 <b>Вывод средств партнёрской программы проекта «так называемый SPARK»</b>%s

Чтобы запросить выплату накопленного вознаграждения:
1. Откройте партнёрский кабинет по кнопке ниже
2. Укажите сумму и реквизиты (СБП / номер карты)
3. Заявка будет обработана в течение 24 часов`, balanceInfo)

	btnPartner := tu.InlineKeyboardButton("Открыть кабинет партнёра ➔").WithURL(s.cfg.FrontendURL + "/partner")
	keyboard := tu.InlineKeyboard(tu.InlineKeyboardRow(btnPartner))

	m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(keyboard)
	if s.bot != nil {
		_, _ = s.bot.SendMessage(m)
	}
}

func (s *BotService) sendUpgradeOptions(chatID telego.ChatID, from *telego.User) {
	if s.bot == nil {
		return
	}
	pricing := s.getPricing()

	var user models.User
	userFound := false
	if from != nil && s.db != nil {
		if err := s.db.Where("telegram_id = ?", from.ID).First(&user).Error; err == nil {
			userFound = true
		}
	}

	if !userFound || !user.HasAccess {
		reply := `ℹ️ <b>Апгрейд тарифа</b>

У вас пока нет активного тарифа. Выберите подходящий тариф для старта подготовки:`
		m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(PaymentKeyboard(pricing))
		_, _ = s.bot.SendMessage(m)
		return
	}

	currentTier := strings.ToLower(strings.TrimSpace(user.Tier))
	if currentTier == "vip" {
		reply := `👑 <b>У вас уже максимальный тариф VIP!</b>

Вам доступны все материалы, индивидуальные Zoom-интервью 1-на-1 и персональное сопровождение так называемого Иля (@ilyan_vas).`
		btnCurator := tu.InlineKeyboardButton("Написать так называемому Илю").WithURL("https://t.me/ilyan_vas")
		btnMenu := tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu")
		kb := tu.InlineKeyboard(tu.InlineKeyboardRow(btnCurator), tu.InlineKeyboardRow(btnMenu))
		m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
		_, _ = s.bot.SendMessage(m)
		return
	}

	if currentTier == "basic" || currentTier == "basic_feedback" {
		baseCost := pricing.BasicPrice
		currentTitle := "Базовый"
		if currentTier == "basic_feedback" {
			baseCost = pricing.BasicFeedbackPrice
			if baseCost <= 0 {
				baseCost = 5000.0
			}
			currentTitle = "Базовый + 1 раунд ОС"
		}
		diffAcc := pricing.AcceleratorPrice - baseCost
		if diffAcc <= 0 {
			diffAcc = 2910.0
		}
		diffVIP := pricing.VIPPrice - baseCost
		if diffVIP <= 0 {
			diffVIP = 10910.0
		}

		diffAccPayable := money.GrossUpNPDTaxRubles(diffAcc)
		diffVIPPayable := money.GrossUpNPDTaxRubles(diffVIP)

		reply := fmt.Sprintf(`🚀 <b>Апгрейд тарифа «%s»</b>

Ваш текущий тариф: <b>%s</b> (%s ₽).
Вы можете перейти на тариф с менторством или VIP, доплатив только разницу (с учётом налога НПД 4%% и чека ФНС):

• <b>Акселератор:</b> доплата <b>%s ₽</b> (вместо %s ₽)
  <i>+ Личный аудит всех эссе и резюме</i>
  <i>+ Созвон 45–60 мин: симуляция 20-мин интервью 1-на-1 с разбором</i>
  <i>+ Визовый гайд J-1 и приватный Telegram-канал</i>

• <b>VIP:</b> доплата <b>%s ₽</b> (вместо %s ₽)
  <i>+ Всё из Акселератора + 3 мок-интервью</i>
  <i>+ Приоритетный личный чат до вылета в США</i>

Выберите вариант апгрейда:`,
			currentTitle,
			currentTitle,
			formatPriceRub(money.GrossUpNPDTaxInt(int(baseCost))),
			formatPriceRub(int(diffAccPayable)),
			formatPriceRub(money.GrossUpNPDTaxInt(int(pricing.AcceleratorPrice))),
			formatPriceRub(int(diffVIPPayable)),
			formatPriceRub(money.GrossUpNPDTaxInt(int(pricing.VIPPrice))),
		)
		m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(UpgradeOptionsKeyboard("basic", diffAccPayable, diffVIPPayable))
		_, _ = s.bot.SendMessage(m)
		return
	}

	// Default: currentTier == accelerator
	diff := pricing.VIPPrice - pricing.AcceleratorPrice
	if diff <= 0 {
		diff = 8000.0
	}
	diffPayable := money.GrossUpNPDTaxRubles(diff)

	reply := fmt.Sprintf(`👑 <b>Апгрейд тарифа «Акселератор» до VIP</b>

Ваш текущий тариф: <b>Акселератор</b> (%s ₽).
Вы можете перейти на максимальный уровень <b>VIP</b>, доплатив только разницу (с учётом налога НПД 4%% и чека ФНС):

• <b>VIP:</b> доплата <b>%s ₽</b> (вместо %s ₽)
  <i>+ Персональное менторство так называемого Иля 24/7</i>
  <i>+ Неограниченный аудит всех эссе и документов</i>
  <i>+ Личное сопровождение визового этапа (J-1)</i>

Нажмите кнопку ниже, чтобы перейти на VIP:`,
		formatPriceRub(money.GrossUpNPDTaxInt(int(pricing.AcceleratorPrice))),
		formatPriceRub(int(diffPayable)),
		formatPriceRub(money.GrossUpNPDTaxInt(int(pricing.VIPPrice))),
	)
	m := tu.Message(chatID, reply).WithParseMode(telego.ModeHTML).WithReplyMarkup(UpgradeOptionsKeyboard("accelerator", diffPayable))
	_, _ = s.bot.SendMessage(m)
}

func (s *BotService) handleUpgradePayment(chatID telego.ChatID, from *telego.User, targetTier string, amountDiff float64) {
	netDiff := amountDiff
	payableDiff := money.GrossUpNPDTaxRubles(netDiff)
	taxPart := int(payableDiff) - int(math.Round(netDiff))

	session := s.getSession(chatID.ID)
	session.State = StateWaitingReceipt
	session.IsUpgrade = true
	session.UpgradeToTier = targetTier
	session.SelectedTier = targetTier
	session.UpgradeAmount = payableDiff

	if from != nil && s.db != nil {
		var u models.User
		if err := s.db.Where("telegram_id = ?", from.ID).First(&u).Error; err == nil {
			session.UpgradeFromTier = u.Tier
		}
	}

	if s.bot == nil {
		return
	}

	targetName := "Акселератор"
	if targetTier == "vip" {
		targetName = "VIP"
	}

	pricing := s.getPricing()
	bankName := pricing.BankName
	if strings.TrimSpace(bankName) == "" {
		bankName = "БСПБ (Банк «Санкт-Петербург»)"
	}

	s.recordOrderIntent(from, targetTier, payableDiff, session.PromoCode, "telegram_sbp")

	text := fmt.Sprintf(`🚀 <b>Оплата апгрейда до тарифа «%s»</b>

💰 <b>Сумма доплаты: %s ₽</b>
<i>Включая налог НПД 4%% (%s ₽ + %s ₽) — официальный чек ФНС придёт в этот чат автоматически.</i>

🏛 <b>Оплата через СБП (0%% без комиссии):</b>
• Банк: <b>%s</b>
• Номер телефона: <code>+7 981 163-36-91</code>
• Получатель: <b>Васюнин Илья Олегович</b>
• Назначение платежа: <code>SPARK Апгрейд %s</code>

📎 <b>Как завершить апгрейд:</b>
1. Переведите точную сумму доплаты (<b>%s ₽</b>) через СБП.
2. <b>Отправьте скриншот чека прямо сюда в чат бота!</b>
3. Так называемый Иль подтвердит оплату и обновит ваш тариф.`, targetName, formatPriceRub(int(payableDiff)), formatPriceRub(int(math.Round(netDiff))), formatPriceRub(taxPart), bankName, strings.ToUpper(targetTier), formatPriceRub(int(payableDiff)))

	kb := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("💬 Написать так называемому Илю").WithURL("https://t.me/ilyan_vas"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton("⬅️ В главное меню").WithCallbackData("action_menu"),
		),
	)

	m := tu.Message(chatID, text).WithParseMode(telego.ModeHTML).WithReplyMarkup(kb)
	_, _ = s.bot.SendMessage(m)
}
