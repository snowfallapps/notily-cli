package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type replyFailure struct {
	Code             string     `json:"code,omitempty"`
	Message          string     `json:"message,omitempty"`
	MaxBytes         int        `json:"max_bytes,omitempty"`
	MaxCharacters    int        `json:"max_characters,omitempty"`
	ActualCharacters int        `json:"actual_characters,omitempty"`
	Used             *int64     `json:"used,omitempty"`
	Limit            int64      `json:"limit,omitempty"`
	Required         int64      `json:"required,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
}

func readRequestError(response *http.Response) error {
	if response.StatusCode == http.StatusUnauthorized {
		return errUnauthorized
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err == nil && len(body) <= 4096 {
		var failure replyFailure
		if json.Unmarshal(body, &failure) == nil && failure.Code != "" {
			return failure.responseError(response)
		}
		message := strings.TrimSpace(string(body))
		// Preserve the API's short plain-text 4xx messages without printing proxy pages.
		if response.StatusCode >= 400 && response.StatusCode < 500 &&
			strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain") && len(message) > 0 && len(message) <= 256 &&
			strings.IndexFunc(message, unicode.IsControl) == -1 {
			return responseFailure(response, message)
		}
	}
	return replyFailure{}.responseError(response)
}

func (failure replyFailure) responseError(response *http.Response) error {
	if response.StatusCode == http.StatusUnauthorized || failure.Code == "invalid_token" {
		return errUnauthorized
	}
	var message string
	switch {
	case failure.Code == "attachment_too_large" && (failure.MaxBytes > 0 || failure.Limit > 0):
		limit := max(int64(failure.MaxBytes), failure.Limit)
		message = fmt.Sprintf("attachment exceeds the %d-byte limit", limit)
		if failure.Required > limit {
			message += fmt.Sprintf(" (at least %d bytes submitted)", failure.Required)
		}
	case failure.Code == "library_storage_limit" && failure.Used != nil && failure.Limit > 0 && failure.Required > 0:
		message = fmt.Sprintf("not enough Library space (%d of %d bytes used; attachment needs %d bytes)",
			*failure.Used, failure.Limit, failure.Required)
	case (failure.Code == "messages_daily_limit" || failure.Code == "messages_monthly_limit" || failure.Code == "endpoint_limit") &&
		failure.Used != nil && failure.Limit > 0:
		label := map[string]string{"messages_daily_limit": "daily message", "messages_monthly_limit": "monthly message", "endpoint_limit": "Endpoint"}[failure.Code]
		message = fmt.Sprintf("%s limit reached (%d of %d used)", label, *failure.Used, failure.Limit)
	case (failure.Code == "title_too_long" || failure.Code == "content_too_long") && failure.MaxCharacters > 0:
		field, _, _ := strings.Cut(failure.Code, "_")
		message = fmt.Sprintf("%s exceeds the %d-character limit", field, failure.MaxCharacters)
		if failure.ActualCharacters > 0 {
			message += fmt.Sprintf(" (%d characters submitted)", failure.ActualCharacters)
		}
	case response.StatusCode >= 400 && response.StatusCode < 500 && len(failure.Message) > 0 && len(failure.Message) <= 256 &&
		strings.IndexFunc(failure.Message, unicode.IsControl) == -1:
		message = failure.Message
	case failure.Code != "":
		message = deliveryReason(failure.Code)
	default:
		switch response.StatusCode {
		case http.StatusForbidden:
			message = "this device does not have permission for this operation"
		case http.StatusNotFound:
			message = "the requested resource was not found"
		case http.StatusTooManyRequests:
			message = "request limit reached"
		case http.StatusRequestEntityTooLarge:
			message = "the request exceeds the server's size limit"
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			message = "the server is temporarily unavailable"
		case http.StatusInternalServerError:
			message = "the server could not complete the request"
		default:
			message = http.StatusText(response.StatusCode)
			if message == "" || response.StatusCode < 400 {
				message = "unexpected server response"
			}
		}
	}
	if failure.ResetsAt != nil && failure.ResetsAt.After(time.Now()) {
		message += "; resets " + failure.ResetsAt.Local().Format(time.RFC3339)
		return fmt.Errorf("%s (HTTP %d)", message, response.StatusCode)
	}
	return responseFailure(response, message)
}

func responseFailure(response *http.Response, message string) error {
	if after := response.Header.Get("Retry-After"); after != "" {
		if seconds, err := strconv.Atoi(after); err == nil && seconds > 0 {
			message += fmt.Sprintf("; try again in %d seconds", seconds)
		} else if at, err := http.ParseTime(after); err == nil && at.After(time.Now()) {
			message += "; try again after " + at.Local().Format(time.RFC3339)
		}
	}
	return fmt.Errorf("%s (HTTP %d)", message, response.StatusCode)
}

func unconfirmedSendError(action, id, key string, err error) error {
	var next string
	if id != "" {
		next = fmt.Sprintf("check the current receipt with `notily messages show %s`", id)
	} else if key != "" {
		next = "repeat the same send with the same idempotency key"
	} else {
		next = "check delivery before sending again to avoid duplicates"
	}
	if err == nil {
		return errors.New(action + " outcome could not be confirmed; " + next)
	}
	return fmt.Errorf("%s outcome could not be confirmed; %s: %w", action, next, err)
}
