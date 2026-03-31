package main

import (
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func formatState(state string) string {
	switch state {
	case "blacklisted":
		return "в черном списке (замечен в Telega) ⛔"
	case "not":
		return "проверено: в Telega не найден ✅"
	default:
		return "ошибка проверки, попробуйте позже"
	}
}

var idRe = regexp.MustCompile(`\d+`)

func parseIDs(input string) []int64 {
	matches := idRe.FindAllString(input, -1)
	if len(matches) == 0 {
		return nil
	}

	result := make([]int64, 0, len(matches))
	seen := map[int64]struct{}{}
	for _, m := range matches {
		id, err := strconv.ParseInt(m, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func shortUser(user *tgbotapi.User) string {
	if user == nil {
		return "Пользователь"
	}
	full := strings.TrimSpace(user.FirstName + " " + user.LastName)
	if full != "" {
		return full
	}
	if user.UserName != "" {
		return "@" + user.UserName
	}
	return fmt.Sprintf("user_%d", user.ID)
}

func extractForwardedUser(msg *tgbotapi.Message) (*tgbotapi.User, string) {
	if msg == nil {
		return nil, "Сообщение пустое."
	}
	if msg.ForwardFrom != nil {
		return msg.ForwardFrom, ""
	}
	if strings.TrimSpace(msg.ForwardSenderName) != "" {
		return nil, "Автор пересылки скрыл аккаунт в настройках Telegram, ID недоступен."
	}
	if msg.ForwardFromChat != nil {
		return nil, "Это пересылка из канала/чата, а не от конкретного пользователя."
	}
	return nil, "В этой пересылке Telegram не передал ID отправителя."
}

func resolveUserFromMessage(msg *tgbotapi.Message) (*tgbotapi.User, string) {
	if msg == nil {
		return nil, "Сообщение пустое."
	}
	if msg.ForwardFrom != nil || msg.ForwardFromChat != nil || strings.TrimSpace(msg.ForwardSenderName) != "" {
		u, _ := extractForwardedUser(msg)
		if u != nil {
			return u, ""
		}
	}
	if msg.From != nil {
		return msg.From, ""
	}
	return nil, "Не удалось определить автора сообщения."
}

func shouldHandleCommand(msg *tgbotapi.Message, botUsername string) bool {
	if msg == nil || !msg.IsCommand() {
		return false
	}
	cmdWithAt := strings.TrimSpace(msg.CommandWithAt())
	if cmdWithAt == "" {
		return true
	}
	cmdWithAt = strings.TrimPrefix(cmdWithAt, "/")
	atPos := strings.Index(cmdWithAt, "@")
	if atPos == -1 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(cmdWithAt[atPos+1:]))
	if target == "" {
		return true
	}
	self := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(botUsername), "@"))
	return target == self
}

func safeSend(bot *tgbotapi.BotAPI, chatID int64, text string) {
	if len(text) > maxTelegramMsgLength {
		text = text[:maxTelegramMsgLength] + "\n..."
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.DisableWebPagePreview = true
	if _, err := bot.Send(msg); err != nil {
		log.Printf("send failed: %v", err)
	}
}

func safeReply(bot *tgbotapi.BotAPI, chatID int64, replyTo int, text string) {
	if len(text) > maxTelegramMsgLength {
		text = text[:maxTelegramMsgLength] + "\n..."
	}
	msg := tgbotapi.NewMessage(chatID, text)
	msg.DisableWebPagePreview = true
	msg.ReplyToMessageID = replyTo
	msg.AllowSendingWithoutReply = true
	if _, err := bot.Send(msg); err != nil {
		log.Printf("reply failed: %v", err)
	}
}

func safeReplyHTML(bot *tgbotapi.BotAPI, chatID int64, replyTo int, htmlText string) {
	if len(htmlText) > maxTelegramMsgLength {
		htmlText = htmlText[:maxTelegramMsgLength] + "\n..."
	}
	msg := tgbotapi.NewMessage(chatID, htmlText)
	msg.ParseMode = "HTML"
	msg.DisableWebPagePreview = true
	msg.ReplyToMessageID = replyTo
	msg.AllowSendingWithoutReply = true
	if _, err := bot.Send(msg); err != nil {
		log.Printf("reply html failed: %v", err)
	}
}

func isChatAdmin(bot *tgbotapi.BotAPI, chatID int64, userID int64) bool {
	cfg := tgbotapi.GetChatMemberConfig{
		ChatConfigWithUser: tgbotapi.ChatConfigWithUser{ChatID: chatID, UserID: userID},
	}
	member, err := bot.GetChatMember(cfg)
	if err != nil {
		return false
	}
	return member.Status == "administrator" || member.Status == "creator"
}

func handleCheckSingle(bot *tgbotapi.BotAPI, detector *Detector, chat *tgbotapi.Chat, replyTo int, userID int64, label string) {
	chatID := int64(0)
	if chat != nil {
		chatID = chat.ID
	}
	state, err := detector.check(userID)
	if err != nil {
		safeReply(bot, chatID, replyTo, fmt.Sprintf("Ошибка проверки `%d`: %v", userID, err))
		return
	}
	if state == "not" {
		safeReply(bot, chatID, replyTo, fmt.Sprintf("%s %s", label, formatState(state)))
		return
	}
	safeReply(bot, chatID, replyTo, fmt.Sprintf("%s (`%d`) %s", label, userID, formatState(state)))
}

func buildBatchReport(detector *Detector, chat *tgbotapi.Chat, items map[int64]string, botID int64) string {
	ids := make([]int64, 0, len(items))
	for id := range items {
		if id == botID {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	if len(ids) > maxBatchCheckInChat {
		ids = ids[:maxBatchCheckInChat]
	}

	type checkResult struct {
		state string
		err   error
	}
	results := make([]checkResult, len(ids))

	workers := detector.lookupConcurrency()
	if workers > len(ids) {
		workers = len(ids)
	}
	if workers < 1 {
		workers = 1
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				state, err := detector.check(ids[i])
				results[i] = checkResult{state: state, err: err}
			}
		}()
	}
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	var blackLines []string
	var errLines []string
	var blackCnt, notCnt, errCnt int
	for i, id := range ids {
		state := results[i].state
		err := results[i].err
		name := items[id]
		if name == "" {
			name = fmt.Sprintf("user_%d", id)
		}
		if err != nil {
			errCnt++
			if len(errLines) < maxReportLines {
				errLines = append(errLines, fmt.Sprintf("%s (`%d`) ❌ ошибка", name, id))
			}
			continue
		}
		if state == "blacklisted" {
			blackCnt++
			if len(blackLines) < maxReportLines {
				blackLines = append(blackLines, fmt.Sprintf("%s (`%d`) %s", name, id, formatState(state)))
			}
		} else if state == "not" {
			notCnt++
		}
	}

	head := fmt.Sprintf(
		"Проверка завершена.\nВсего: %d\n⛔ В черном списке: %d\n✅ Не найдено: %d\n❌ Ошибок: %d",
		len(ids), blackCnt, notCnt, errCnt,
	)

	if len(blackLines) == 0 && len(errLines) == 0 {
		return head
	}

	var sections []string
	if len(blackLines) > 0 {
		sections = append(sections, "Найдены в Telega:\n"+strings.Join(blackLines, "\n"))
	}
	if len(errLines) > 0 {
		sections = append(sections, "Ошибки:\n"+strings.Join(errLines, "\n"))
	}

	if len(items) > len(ids) {
		sections = append(sections, fmt.Sprintf("Проверены первые %d из %d участников.", len(ids), len(items)))
	}

	return head + "\n\n" + strings.Join(sections, "\n\n")
}
