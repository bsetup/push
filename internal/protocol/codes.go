package protocol

import (
	"errors"
	"net/http"
	"strconv"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/tenant"
)

type Code int

const (
	CodeWrongChannelID            Code = 4010
	CodeCouldNotGetLastMessages   Code = 4011
	CodePublicChannelIDRequired   Code = 4012
	CodeWrongRequestData          Code = 4013
	CodeCommandNotAllowed         Code = 4014
	CodeWrongRequestCommand       Code = 4015
	CodeTooManyMessages           Code = 4016
	CodeNoChannelsFound           Code = 4017
	CodeTooManyChannels           Code = 4018
	CodeInvalidChannelID          Code = 4019
	CodePrivateChannelNotAllowed  Code = 4020
	CodeInvalidChannelSignature   Code = 4021
	CodeEmptyRequest              Code = 4022
	CodeVerificationQueryRequired Code = 4024
	CodeClientIDRequired          Code = 4025
	CodeWrongRequestSignature     Code = 4026
	CodeTooManyConnections        Code = 4029
	CodeWrongChannelStatsRequest  Code = 4030
	CodeWrongServerStatsRequest   Code = 4031
	CodeBadJSONRequest            Code = 4032
	CodeNoMethodProperty          Code = 4033
	CodeNoParamsProperty          Code = 4034
	CodeUnknownCommand            Code = 4035
	CodeWrongClientID             Code = 4036
)

const CodeProtocolV5NotSupported Code = 4001

const codeSuccess Code = 4000

var codeTexts = map[Code]string{
	CodeProtocolV5NotSupported:    "Protocol v5 is not supported.",
	CodeWrongChannelID:            "Wrong Channel Id.",
	CodeCouldNotGetLastMessages:   "Couldn't get last messages.",
	CodePublicChannelIDRequired:   "Public Channel Id is Required.",
	CodeWrongRequestData:          "Wrong Request Data.",
	CodeCommandNotAllowed:         "Request command is not allowed.",
	CodeWrongRequestCommand:       "Wrong Request Command.",
	CodeTooManyMessages:           "Request exceeded the maximum number of messages.",
	CodeNoChannelsFound:           "No channels found.",
	CodeTooManyChannels:           "Request exceeded the maximum number of channels.",
	CodeInvalidChannelID:          "Request has an invalid channel id.",
	CodePrivateChannelNotAllowed:  "Private channel is not allowed.",
	CodeInvalidChannelSignature:   "Channel has an invalid signature.",
	CodeEmptyRequest:              "Empty request.",
	CodeVerificationQueryRequired: "A verification query is required.",
	CodeClientIDRequired:          "Client Id is required.",
	CodeWrongRequestSignature:     "Wrong request signature.",
	CodeTooManyConnections:        "Too many connections",
	CodeWrongChannelStatsRequest:  "Wrong ChannelStats Request.",
	CodeWrongServerStatsRequest:   "Wrong ServerStats Request.",
	CodeBadJSONRequest:            "Bad JSON request.",
	CodeNoMethodProperty:          "JSON object doesn't have 'method' property.",
	CodeNoParamsProperty:          "JSON object doesn't have 'params' property.",
	CodeUnknownCommand:            "Unknown command.",
	CodeWrongClientID:             "Wrong Client Id.",
}

func (c Code) Text() string { return codeTexts[c] }

func (c Code) StatusText() string {
	text := c.Text()
	if text == "" {
		return ""
	}
	return strconv.Itoa(int(c)) + ": " + text
}

func (c Code) HTTPStatus() int {
	if c < 1000 {
		return int(c)
	}
	switch c {
	case codeSuccess:
		return http.StatusOK
	case CodeTooManyConnections:
		return http.StatusTooManyRequests
	default:
		return http.StatusBadRequest
	}
}

func (c Code) CloseCode() int {
	if c < 1000 {
		return 1000
	}
	return int(c)
}

// Частные ошибки должны предшествовать общим: первое совпадение errors.Is выигрывает.
var errorCodes = []struct {
	err  error
	code Code
}{
	{channel.ErrWrongChannelID, CodeWrongChannelID},
	{tenant.ErrTenantRequired, CodeClientIDRequired},
	{tenant.ErrUnknownTenant, CodeWrongClientID},
	{tenant.ErrPublishUnauthorized, CodeWrongRequestSignature},
}

// Coded избегает обратного импорта push в protocol и цикла импортов.
type Coded interface {
	error
	Code() Code
}

// CodeOf возвращает false, если прикладного кода нет.
func CodeOf(err error) (Code, bool) {
	var coded Coded
	if errors.As(err, &coded) {
		return coded.Code(), true
	}
	for _, m := range errorCodes {
		if errors.Is(err, m.err) {
			return m.code, true
		}
	}
	return 0, false
}
