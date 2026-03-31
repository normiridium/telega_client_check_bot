package main

import "time"

const (
	callsBaseURL         = "https://calls.okcdn.ru"
	callsAPIKey          = "CHKIPMKGDIHBABABA"
	sessionData          = `{"device_id":"telega_alert","version":2,"client_version":"android_8","client_type":"SDK_ANDROID"}`
	lookupTTL            = 6 * time.Hour
	defaultDBFile        = "./bot.db"
	defaultLookupWorkers = 8
	defaultHTTPTimeout   = 30 * time.Second
	maxBatchCheckInChat  = 200
	maxReportLines       = 60
	maxTelegramMsgLength = 3900
)
