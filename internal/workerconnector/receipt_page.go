package workerconnector

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// Raw JSON must retain its bounded representation through custody and delivery. HTML/JavaScript
// escaping is unnecessary on this private JSON transport and can multiply a valid payload's size.
// Identity digests and replay comparisons deliberately keep their existing canonical encoder.
func encodeWireJSON(value any) ([]byte, error) {
	return jsonv2.Marshal(value, json.DefaultOptionsV1(), jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false))
}

type receiptPage struct {
	poll   workerproto.Poll
	cursor string
	issue  error
}

// maximumUntakenBytes is the part of a poll that results the controller was already offered and did
// not take may use together, so several large ones leave room for activity. They take turns.
const maximumUntakenBytes = workerproto.MaxDocumentBytes / 2

func (j *journal) nextReceiptPage(base workerproto.Poll, entries []journalEntry, untaken map[string]bool) (receiptPage, error) {
	page := receiptPage{poll: base}
	if err := base.Validate(); err != nil {
		return page, fmt.Errorf("validate outbound worker hello: %w", err)
	}
	hello, err := encodeWireJSON(base)
	if err != nil || len(hello) > workerproto.MaxDocumentBytes {
		return page, errors.New("worker hello exceeds transport bound")
	}
	if cursor, err := os.ReadFile(j.receiptScanPath()); err == nil {
		if !reference(string(cursor), 256) {
			return page, errors.New("worker receipt scan cursor is malformed")
		}
		index := sort.Search(len(entries), func(index int) bool { return entries[index].CommandID > string(cursor) })
		entries = append(entries[index:], entries[:index]...)
	} else if !errors.Is(err, os.ErrNotExist) {
		return page, fmt.Errorf("read worker receipt scan cursor: %w", err)
	}
	remaining := workerproto.MaxDocumentBytes - len(hello)
	untakenBytes, skipped := 0, false
	// The next scan starts at the first result this page skipped, so each gets its turn.
	advance := func(id string) {
		if !skipped {
			page.cursor = id
		}
	}
	for index, entry := range entries {
		if index == workerproto.MaxBatchItems {
			break
		}
		// Validate a receipt on its own first: an old unsendable result must not prevent
		// healthy siblings from settling, but its original custody must remain untouched.
		byteSize, deliverable := receiptWireSize(base, entry)
		if !deliverable {
			if page.issue == nil {
				page.issue = fmt.Errorf("worker receipt %q cannot be delivered (%d encoded bytes); custody retained", entry.CommandID, byteSize)
			}
			advance(entry.CommandID)
			continue
		}
		// The wire poll starts with two empty arrays. Each receipt adds its
		// own bytes and a comma for each array it extends past the first item.
		extra := byteSize - len(hello)
		if len(page.poll.AcknowledgedCommandIDs) > 0 {
			extra++
		}
		if entry.Result != nil && len(page.poll.CommandResults) > 0 {
			extra++
		}
		if untaken[entry.CommandID] {
			if untakenBytes > 0 && untakenBytes+extra > maximumUntakenBytes {
				skipped = true
				continue
			}
			untakenBytes += extra
		}
		if extra > remaining {
			// This unit fits a fresh page. Let it lead the next scan rather than
			// continually filling around a large result with smaller later receipts.
			break
		}
		remaining -= extra
		page.poll = appendReceipt(page.poll, entry)
		advance(entry.CommandID)
	}
	return page, nil
}

// settlementPending reports a result the controller has not been offered yet, on this page or a
// later one. Activity waits for it. A result that can never be sent, or that the controller was
// offered and did not take, may be there for good, so it must not hold every session's activity.
func settlementPending(base workerproto.Poll, entries []journalEntry, untaken map[string]bool) bool {
	return slices.ContainsFunc(entries, func(entry journalEntry) bool {
		if entry.Result == nil || untaken[entry.CommandID] {
			return false
		}
		_, deliverable := receiptWireSize(base, entry)
		return deliverable
	})
}

func receiptWireSize(base workerproto.Poll, entry journalEntry) (int, bool) {
	single := appendReceipt(base, entry)
	encoded, err := encodeWireJSON(single)
	identityMatches := entry.Result == nil || (entry.Result.CommandID == entry.CommandID &&
		entry.Result.OperationKey == entry.Command.IdempotencyKey)
	return len(encoded), err == nil && identityMatches && single.Validate() == nil && len(encoded) <= workerproto.MaxDocumentBytes
}

func appendReceipt(poll workerproto.Poll, entry journalEntry) workerproto.Poll {
	poll.AcknowledgedCommandIDs = append(poll.AcknowledgedCommandIDs, entry.CommandID)
	if entry.Result != nil {
		poll.CommandResults = append(poll.CommandResults, *entry.Result)
	}
	return poll
}

func (j *journal) receiptScanPath() string { return filepath.Join(j.dir, ".receipt-scan") }

func (j *journal) advanceReceiptScan(commandID string) error {
	if commandID == "" {
		return nil
	}
	if !reference(commandID, 256) {
		return errors.New("worker receipt scan cursor is malformed")
	}
	if err := config.WriteFileAtomic(j.receiptScanPath(), []byte(commandID)); err != nil {
		return fmt.Errorf("write worker receipt scan cursor: %w", err)
	}
	return nil
}
