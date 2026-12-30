package ntopng

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

const maxLoggedResponse = 512

// We keep v1's rules because v2's defaults match names by exact case, which would silently leave `ip` empty.
// Legacy error reporting is the one exception, because it validates the whole input in a separate pass first.
var jsonOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))

func getHttpResponseBody(client *http.Client, req *http.Request) (*[]byte, int, error) {
	var body []byte
	resp, err := client.Do(req)
	if err != nil {
		return &body, 0, err
	}
	defer resp.Body.Close()

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return &body, resp.StatusCode, fmt.Errorf("reading response body: %w", err)
	}
	return &body, resp.StatusCode, nil
}

func getRawJsonFromNtopResponse(body *[]byte) (json.RawMessage, error) {
	var ntopResponse ntopResponse
	err := jsonv2.Unmarshal(*body, &ntopResponse, jsonOptions)
	if err != nil {
		return nil, err
	}

	if ntopResponse.RcStr != "OK" {
		return nil, fmt.Errorf("interface response from ntopng was not successful. Response code: '%s'",
			ntopResponse.RcStr)
	}

	// A valid empty list is still a payload, whereas a missing or null one means that ntopng didn't answer us
	if len(ntopResponse.Rsp) == 0 || string(ntopResponse.Rsp) == "null" {
		return nil, errNoPayload
	}

	return ntopResponse.Rsp, nil
}

// skippedItems tracks the list items that we left out of a scrape, keeping only the first error so that a
// response full of bad items doesn't flood the log
type skippedItems struct {
	count int
	first error
}

func (s *skippedItems) add(err error) {
	if s.count == 0 {
		s.first = err
	}
	s.count++
}

// decodeList decodes a JSON list so that an item we can't use only costs us that item. Broken JSON still
// fails the whole list, because we can't tell where the next item starts.
func decodeList[T any](raw json.RawMessage) ([]T, skippedItems, error) {
	var items []T
	var skipped skippedItems
	// Going item by item scans the input twice, so we only pay for that once we know that something is off
	if err := jsonv2.Unmarshal(raw, &items, jsonOptions); err == nil {
		return items, skipped, nil
	}
	items = nil
	dec := jsontext.NewDecoder(bytes.NewBuffer(raw), jsonOptions)
	start, err := dec.ReadToken()
	if err != nil {
		return nil, skipped, err
	}
	if start.Kind() != '[' {
		return nil, skipped, fmt.Errorf("expected a list, got: %s", start.Kind())
	}
	for dec.PeekKind() != ']' {
		// PeekKind reports broken JSON as an invalid kind, which ReadValue then turns into the error
		value, err := dec.ReadValue()
		if err != nil {
			return nil, skipped, err
		}
		var item T
		if err := jsonv2.Unmarshal(value, &item, jsonOptions); err != nil {
			skipped.add(err)
			continue
		}
		items = append(items, item)
	}
	return items, skipped, nil
}

// checkSkipped counts and logs the items that we left out of a scrape. It only fails the scrape when there's
// nothing usable left, because that looks like the API changing rather than a few odd items.
func (c *Controller) checkSkipped(target, ifName string, skipped skippedItems, usable int) error {
	if skipped.count == 0 {
		return nil
	}
	c.requestMetrics.countError(target, ifName, reasonParse)
	if usable == 0 {
		return fmt.Errorf("couldn't use any of the %d %s items from ntopng, first error: %w",
			skipped.count, target, skipped.first)
	}
	fmt.Printf("skipped %d of %d %s items for interface '%s', first error: %v\n",
		skipped.count, skipped.count+usable, target, ifName, skipped.first)
	return nil
}

func (c *Controller) ResolveIfID(inputIfID int) (string, error) {
	for ifName, ifID := range c.ifList {
		if ifID == inputIfID {
			return ifName, nil
		}
	}
	return "", fmt.Errorf("could not find an interface name for ifid: %d", inputIfID)
}

// resolveIfNameOrID falls back to the numeric id so that an interface we can't name still gives us a
// usable metric label rather than an empty one
func (c *Controller) resolveIfNameOrID(inputIfID int) string {
	if ifName, err := c.ResolveIfID(inputIfID); err == nil {
		return ifName
	}
	return strconv.Itoa(inputIfID)
}

// responseSuffix appends ntopng's response to an error for debugging, truncated because a host list
// response can run to megabytes and we don't want that landing in the log on every failed scrape.
func responseSuffix(body *[]byte) string {
	if body == nil || len(*body) == 0 {
		return ""
	}
	if len(*body) > maxLoggedResponse {
		return fmt.Sprintf(", response: '%s' (truncated)", (*body)[:maxLoggedResponse])
	}
	return fmt.Sprintf(", response: '%s'", *body)
}
