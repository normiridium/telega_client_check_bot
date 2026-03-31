package main

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func main() {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN is required")
	}

	dbFile := strings.TrimSpace(os.Getenv("BOT_DB_FILE"))
	if dbFile == "" {
		dbFile = strings.TrimSpace(os.Getenv("BOT_SETTINGS_DB"))
	}
	if dbFile == "" {
		dbFile = defaultDBFile
	}

	checkOnJoin := true
	if v := strings.TrimSpace(strings.ToLower(os.Getenv("CHECK_ON_JOIN"))); v != "" {
		checkOnJoin = v == "1" || v == "true" || v == "yes"
	}
	lookupWorkers := defaultLookupWorkers
	if v := strings.TrimSpace(os.Getenv("LOOKUP_CONCURRENCY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			lookupWorkers = n
		}
	}
	httpTimeout := defaultHTTPTimeout
	if v := strings.TrimSpace(os.Getenv("LOOKUP_HTTP_TIMEOUT_SEC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			httpTimeout = time.Duration(n) * time.Second
		}
	}

	detector, err := newDetectorWithClient(dbFile, lookupWorkers, newTelegaClient(httpTimeout))
	if err != nil {
		log.Fatalf("failed to init detector db: %v", err)
	}
	defer detector.Close()

	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		log.Fatalf("failed to create bot: %v", err)
	}

	log.Printf("Bot started as @%s", bot.Self.UserName)

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := bot.GetUpdatesChan(u)

	for update := range updates {
		if update.Message == nil {
			continue
		}
		msg := update.Message
		chat := msg.Chat
		if chat == nil {
			continue
		}

		if msg.From != nil {
			detector.rememberUser(chat.ID, msg.From)
		}

		if len(msg.NewChatMembers) > 0 {
			for _, member := range msg.NewChatMembers {
				m := member
				detector.rememberUser(chat.ID, &m)
				if !checkOnJoin || m.IsBot {
					continue
				}
				autobanEnabled, err := detector.autoban(chat.ID)
				if err != nil {
					log.Printf("autoban read failed for chat %d: %v", chat.ID, err)
					autobanEnabled = false
				}
				state, err := detector.check(m.ID)
				if err != nil {
					safeSend(bot, chat.ID, fmt.Sprintf("Новый участник %s (`%d`) — ошибка проверки: %v", shortUser(&m), m.ID, err))
					continue
				}
				if state == "blacklisted" {
					safeSend(bot, chat.ID, fmt.Sprintf("Новый участник %s (`%d`) %s", shortUser(&m), m.ID, formatState(state)))
				} else {
					safeSend(bot, chat.ID, fmt.Sprintf("Новый участник %s %s", shortUser(&m), formatState(state)))
				}
				if state == "blacklisted" && autobanEnabled {
					banCfg := tgbotapi.BanChatMemberConfig{
						ChatMemberConfig: tgbotapi.ChatMemberConfig{ChatID: chat.ID, UserID: m.ID},
						RevokeMessages:   false,
					}
					if _, err := bot.Request(banCfg); err != nil {
						safeSend(bot, chat.ID, fmt.Sprintf("Автобан: не удалось забанить %s (`%d`): %v", shortUser(&m), m.ID, err))
					} else {
						safeSend(bot, chat.ID, fmt.Sprintf("Автобан: %s (`%d`) забанен.", shortUser(&m), m.ID))
					}
				}
			}
		}

		if msg.IsCommand() {
			if !shouldHandleCommand(msg, bot.Self.UserName) {
				continue
			}
			switch msg.Command() {
			case "start", "help":
				autoMode := "выключен"
				if checkOnJoin {
					autoMode = "включен"
				}
				autobanMode := "выключен"
				autobanEnabled, err := detector.autoban(chat.ID)
				if err != nil {
					log.Printf("autoban read failed for chat %d: %v", chat.ID, err)
					autobanEnabled = false
				}
				if autobanEnabled {
					autobanMode = "включен"
				}
				safeReplyHTML(bot, chat.ID, msg.MessageID,
					"<b>Telega Client Check (Mail.ru)</b>\n\n"+
						"Как пользоваться В ЧАТЕ (самое важное):\n"+
						"1) Ответом на сообщение человека: /check\n"+
						"2) По известному ID: /check 123456789\n"+
						"3) Узнать ID по реплаю: /id\n\n"+
						"Личка с ботом:\n"+
						"- отправьте ID числом;\n"+
						"- или перешлите сообщение (если автор не скрыл пересылку).\n\n"+
						fmt.Sprintf("Авто-режим: %s\n", autoMode)+
						fmt.Sprintf("Автобан в этом чате: %s\n", autobanMode)+
						"- новые участники проверяются при входе.\n"+
						"- /autoban — переключить вкл/выкл (только админ чата).\n\n"+
						"Важно: метод проверки вероятностный и не 100%.\n"+
						"Если пользователь не найден, это не гарантирует, что он точно чист.\n\n"+
						"Важно: бот API Telegram не умеет получать полный список всех участников автоматически. "+
						"Команда без ID проверяет только тех, кого бот уже видел в чате.")
			case "autoban":
				if chat.IsPrivate() {
					safeReply(bot, chat.ID, msg.MessageID, "Команда /autoban работает только в группе.")
					break
				}
				if msg.From == nil || !isChatAdmin(bot, chat.ID, msg.From.ID) {
					safeReply(bot, chat.ID, msg.MessageID, "Нужны права администратора чата для /autoban.")
					break
				}
				arg := strings.ToLower(strings.TrimSpace(msg.CommandArguments()))
				if arg != "" {
					safeReply(bot, chat.ID, msg.MessageID, "Используйте только /autoban без аргументов.")
					break
				}
				enabled, err := detector.autoban(chat.ID)
				if err != nil {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("Ошибка чтения настройки автобана: %v", err))
					break
				}
				newState := !enabled
				if err := detector.setAutoban(chat.ID, newState); err != nil {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("Не удалось сохранить настройку автобана: %v", err))
					break
				}
				if newState {
					safeReply(bot, chat.ID, msg.MessageID, "Автобан включен: новые участники с детектом Telega будут автоматически баниться.")
				} else {
					safeReply(bot, chat.ID, msg.MessageID, "Автобан выключен.")
				}
			case "id":
				if msg.ReplyToMessage != nil {
					u, reason := resolveUserFromMessage(msg.ReplyToMessage)
					if u == nil {
						safeReply(bot, chat.ID, msg.MessageID, "Не удалось извлечь ID из сообщения.\n"+reason)
						break
					}
					detector.rememberUser(chat.ID, u)
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("ID пользователя %s: `%d`", shortUser(u), u.ID))
					break
				}
				if msg.From != nil {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("Ваш ID: `%d`", msg.From.ID))
					break
				}
				safeReply(bot, chat.ID, msg.MessageID, "Не удалось определить ID для этого сообщения.")
			case "check_id":
				ids := parseIDs(msg.CommandArguments())
				if len(ids) == 0 {
					safeReply(bot, chat.ID, msg.MessageID, "Укажите ID: /check_id 123456789")
					break
				}
				handleCheckSingle(bot, detector, chat, msg.MessageID, ids[0], "Пользователь")
			case "test":
				var targetID int64
				label := "Пользователь"
				ids := parseIDs(msg.CommandArguments())
				if len(ids) > 0 {
					targetID = ids[0]
				} else if msg.ReplyToMessage != nil {
					u, reason := resolveUserFromMessage(msg.ReplyToMessage)
					if u == nil {
						safeReply(bot, chat.ID, msg.MessageID, "Не удалось извлечь ID из сообщения.\n"+reason)
						break
					}
					detector.rememberUser(chat.ID, u)
					targetID = u.ID
					label = shortUser(u)
				}
				if targetID <= 0 {
					safeReply(bot, chat.ID, msg.MessageID, "Использование: /test <id> или reply + /test")
					break
				}
				state, err := detector.checkFresh(targetID)
				if err != nil {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("TEST ошибка `%d`: %v", targetID, err))
					break
				}
				if state == "not" {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("TEST %s %s", label, formatState(state)))
				} else {
					safeReply(bot, chat.ID, msg.MessageID, fmt.Sprintf("TEST %s (`%d`) %s", label, targetID, formatState(state)))
				}
			case "check", "check_telega":
				args := msg.CommandArguments()
				ids := parseIDs(args)
				if len(ids) > 0 {
					for _, id := range ids {
						handleCheckSingle(bot, detector, chat, msg.MessageID, id, "Пользователь")
					}
					break
				}
				if msg.ReplyToMessage != nil {
					u, reason := resolveUserFromMessage(msg.ReplyToMessage)
					if u == nil {
						safeReply(bot, chat.ID, msg.MessageID, "Не удалось извлечь ID из сообщения.\n"+reason)
						break
					}
					detector.rememberUser(chat.ID, u)
					handleCheckSingle(bot, detector, chat, msg.MessageID, u.ID, shortUser(u))
					break
				}
				known := detector.knownUsers(chat.ID)
				if len(known) == 0 {
					safeReply(bot, chat.ID, msg.MessageID, "Нет пользователей для пакетной проверки. Добавьте ID в команду или ответьте на сообщение пользователя.")
					break
				}
				report := buildBatchReport(detector, chat, known, bot.Self.ID)
				safeReply(bot, chat.ID, msg.MessageID, report)
			default:
			}
			continue
		}

		if chat.IsPrivate() {
			if msg.ForwardFrom != nil || msg.ForwardFromChat != nil || strings.TrimSpace(msg.ForwardSenderName) != "" {
				u, reason := extractForwardedUser(msg)
				if u == nil {
					safeSend(bot, chat.ID, "Не могу извлечь ID из этой пересылки.\n"+reason+"\n\n"+
						"Что сделать прямо сейчас:\n"+
						"1) В общем чате сделайте реплай на его сообщение и отправьте: /check\n"+
						"2) Или получите ID командой /id по реплаю и потом: /check <ID>\n"+
						"3) Или попросите пользователя прислать свой ID.")
					continue
				}
				detector.rememberUser(chat.ID, u)
				handleCheckSingle(bot, detector, chat, msg.MessageID, u.ID, shortUser(u))
				continue
			}
			if txt := strings.TrimSpace(msg.Text); txt != "" {
				ids := parseIDs(txt)
				if len(ids) > 0 {
					handleCheckSingle(bot, detector, chat, msg.MessageID, ids[0], "Пользователь")
					continue
				}
			}
			safeSend(bot, chat.ID, "Перешлите сообщение нужного пользователя или отправьте его ID.\nБыстро: /check 123456789 или /id")
		}
	}
}
