// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package data

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"iter"
	"log/slog"

	"github.com/yousysadmin/mailyard/internal/core/keyset"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/store"
)

// exportChunk is how much of the document is built before it is handed
// to the connection.
const exportChunk = 64 << 10

// exportPageBytes bounds the custom fields one page of subscribers
// carries, since a page bounded by rows alone is as large as whoever
// filled those fields made it.
const exportPageBytes = 1 << 20

// section is one array of the document: its name, and its rows in order.
// each reports whether it stopped at exportRowCap with more to come.
type section struct {
	name string
	each func(ctx context.Context, row func(any) bool) (cut bool, err error)
}

// sections is every array of Export in the order of its fields.
//
// What bounds memory is how each is read. The rows a tenant can make
// large are read ONE AT A TIME by id, the sections that grow per
// recipient in pages, and the rest are short rows somebody created one
// by one. No query is left open between rows: the caller may be slow,
// and a cursor would hold a pooled connection for as long.
func sections(st *store.Store, projID string) []section {
	return []section{
		{"templates", byID(projID, st.Template.ListIDs, st.Template.Get)},
		{"stylesheets", byID(projID, st.Stylesheet.ListIDs, st.Stylesheet.Get)},
		{"languages", whole(projID, st.Language.List)},
		{"contacts", contacts(st, projID)},
		{"subscribers", subscribers(st, projID)},
		{"subscriber_lists", byID(projID, st.SubscriberList.ListIDs, st.SubscriberList.Get)},
		{"suppressions", suppressions(st, projID)},
		{"unsubscribe_lists", whole(projID, st.UnsubscribeList.List)},
		{"webhooks", byID(projID, st.Webhook.ListIDs, st.Webhook.Get)},
		{"smtp_servers", byID(projID, st.SMTPServer.ListIDs, st.SMTPServer.Get)},
		{"domains", whole(projID, st.Domain.List)},
		{"senders", whole(projID, st.Sender.List)},
	}
}

// document yields {"export": ...} in pieces of about exportChunk, the
// bytes of a piece being valid until the next one is asked for. The head
// holds the fields before the first section.
//
// Written by hand around rows the wire encoder wrote, and
// TestTheStreamIsTheDocument holds it to the fields of Export.
func document(ctx context.Context, head *Export, parts []section) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		var buf bytes.Buffer

		// put appends one encoded value and passes the buffer on once
		// it is full. stopped is a reader that went away.
		var failed error
		stopped := false
		put := func(before string, v any) bool {
			raw, err := response.Marshal(v)
			if err != nil {
				failed = err

				return false
			}

			buf.WriteString(before)
			buf.Write(raw)
			if buf.Len() < exportChunk {
				return true
			}

			stopped = !yield(buf.Bytes(), nil)
			buf.Reset()

			return !stopped
		}

		truncated := []string{}
		ok := put(`{"export":{"mailyard_version":`, head.MailyardVersion) &&
			put(`,"exported_at":`, head.ExportedAt) &&
			put(`,"project":`, head.Project)
		for _, p := range parts {
			if !ok {
				break
			}

			buf.WriteString(`,"` + p.name + `":[`)
			comma := ""
			cut, err := p.each(ctx, func(row any) bool {
				ok = put(comma, row)
				comma = ","

				return ok
			})
			if err != nil {
				failed, ok = fmt.Errorf("export %s: %w", p.name, err), false
			}

			buf.WriteString(`]`)
			if cut {
				truncated = append(truncated, p.name)
			}
		}

		ok = ok && put(`,"truncated":`, truncated)
		if stopped {
			return
		}

		if !ok {
			yield(nil, failed)

			return
		}

		buf.WriteString(`}}`)
		yield(buf.Bytes(), nil)
	}
}

// reader is the document as the body of a response.
//
// A failure after the first piece is an error from Read, which ends the
// connection without the end of the body: a caller sees a broken
// download and never a short document that looks complete.
type reader struct {
	next  func() ([]byte, error, bool)
	stop  func()
	done  func()
	piece []byte
}

// openReader builds the first piece, so what fails at once is still an
// error the handler can answer. done runs when the reader is closed.
func openReader(pieces iter.Seq2[[]byte, error], done func()) (*reader, error) {
	next, stop := iter.Pull2(pieces)
	r := &reader{next: next, stop: stop, done: done}
	piece, err, _ := next()
	if err != nil {
		_ = r.Close()

		return nil, err
	}

	r.piece = piece

	return r, nil
}

// Read implements io.Reader.
func (r *reader) Read(p []byte) (int, error) {
	for len(r.piece) == 0 {
		piece, err, ok := r.next()
		if err != nil {
			slog.Error("data export: cut off part way", "err", err)

			return 0, err
		}

		if !ok {
			return 0, io.EOF
		}

		r.piece = piece
	}

	n := copy(p, r.piece)
	r.piece = r.piece[n:]

	return n, nil
}

// Close ends the reading, whether or not it got to the end.
func (r *reader) Close() error {
	defer r.done()
	r.stop()

	return nil
}

// whole reads a section of short rows in one query.
func whole[T any](projID string, list func(context.Context, string) ([]*T, error)) func(context.Context, func(any) bool) (bool, error) {
	return func(ctx context.Context, row func(any) bool) (bool, error) {
		rows, err := list(ctx, projID)
		if err != nil {
			return false, err
		}

		for _, r := range rows {
			if !row(r) {
				break
			}
		}

		return false, nil
	}
}

// byID reads a section one row at a time. A row deleted since its id was
// read is left out.
func byID[T any](projID string,
	ids func(context.Context, string, int) ([]string, error),
	get func(context.Context, string, string) (*T, error),
) func(context.Context, func(any) bool) (bool, error) {
	return func(ctx context.Context, row func(any) bool) (bool, error) {
		list, err := ids(ctx, projID, exportRowCap+1)
		if err != nil {
			return false, err
		}

		for _, id := range list[:min(len(list), exportRowCap)] {
			r, err := get(ctx, projID, id)
			if err != nil {
				return false, err
			}

			if r != nil && !row(r) {
				return false, nil
			}
		}

		return len(list) > exportRowCap, nil
	}
}

// contacts walks the contacts by offset, which is the order their store
// pages in. A short page is the end.
func contacts(st *store.Store, projID string) func(context.Context, func(any) bool) (bool, error) {
	return func(ctx context.Context, row func(any) bool) (bool, error) {
		for offset := 0; offset < exportRowCap; offset += exportPageSize {
			rows, err := st.Contact.List(ctx, projID, "", exportPageSize, offset)
			if err != nil {
				return false, err
			}

			for _, r := range rows {
				if !row(r) {
					return false, nil
				}
			}

			if len(rows) < exportPageSize {
				return false, nil
			}
		}

		return true, nil
	}
}

// subscribers walks the subscribers oldest first. Their pages are
// bounded by size, so only an empty one is the end.
func subscribers(st *store.Store, projID string) func(context.Context, func(any) bool) (bool, error) {
	return func(ctx context.Context, row func(any) bool) (bool, error) {
		var cur keyset.Cursor
		for left := exportRowCap; left > 0; {
			rows, err := st.Subscriber.ListAfter(ctx, projID, cur, min(left, exportPageSize), exportPageBytes)
			if err != nil {
				return false, err
			}

			if len(rows) == 0 {
				return false, nil
			}

			for _, r := range rows {
				if !row(r) {
					return false, nil
				}
			}

			left -= len(rows)
			last := rows[len(rows)-1]
			cur = keyset.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
		}

		return true, nil
	}
}

// suppressions walks the blocked addresses, newest first.
func suppressions(st *store.Store, projID string) func(context.Context, func(any) bool) (bool, error) {
	return func(ctx context.Context, row func(any) bool) (bool, error) {
		// The page must fit inside the store's own backstop: listLimit
		// in the suppression store passes 1..201 through and turns
		// anything else into 51. It was 500 once - the store silently
		// answered 51 rows, the short-page test below read that as the
		// end of the list, and an export carried at most 51
		// suppressions with Truncated empty.
		const page = 200
		var cur keyset.Cursor
		for read := 0; read < exportRowCap; read += page {
			rows, err := st.Suppression.List(ctx, projID, store.SuppressionFilter{Limit: page, Cursor: cur})
			if err != nil {
				return false, err
			}

			for _, r := range rows {
				if !row(r) {
					return false, nil
				}
			}

			if len(rows) < page {
				return false, nil
			}

			last := rows[len(rows)-1]
			cur = keyset.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
		}

		return true, nil
	}
}
