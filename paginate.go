package paginate

import (
	"context"
	"reflect"

	"gorm.io/gorm"
)

// Request is the client input for keyset pagination. Bind it from the query
// string with the ginx subpackage, or fill it in yourself.
type Request struct {
	// Limit is the maximum number of rows to return. Zero means the
	// paginator's default.
	Limit int
	// Cursor is an opaque cursor from a previous response's Meta. Empty means
	// the first page.
	Cursor string
	// Sort is an allowlisted sort token, optionally prefixed with "-" for
	// descending order. Empty means the allowlist's default.
	Sort string
}

// Page is the keyset response envelope.
type Page[T any] struct {
	// Data is never nil: an empty page serialises as [].
	Data []T  `json:"data"`
	Meta Meta `json:"meta"`
}

// Meta describes the page's place in the sequence.
type Meta struct {
	// NextCursor fetches the page after this one. Absent when there is none.
	NextCursor string `json:"next_cursor,omitempty"`
	// PrevCursor fetches the page before this one. Absent on the first page.
	PrevCursor string `json:"prev_cursor,omitempty"`
	// HasMore reports whether a page follows this one. When paging backward it
	// reports the state at the time the request was made: the row the cursor
	// came from may since have been deleted.
	HasMore bool `json:"has_more"`
	// Limit is the limit actually applied, after defaults.
	Limit int `json:"limit"`
}

// Keyset runs a keyset-paginated query.
//
// db may already carry Where, Joins, Preload, Select and a context; paginate
// adds the seek predicate, the ORDER BY and the LIMIT, and nothing else. It
// must not already carry an ORDER BY or a LIMIT, because paginate owns those
// and a caller-supplied ordering would silently break paging.
//
// The caller's db is left untouched: all conditions are added to an isolated
// session.
//
// Errors from this package are *Error and carry a Code; errors from the
// database are returned as they came.
func Keyset[T any](db *gorm.DB, p *Paginator, req Request) (Page[T], error) {
	var empty Page[T]

	if db == nil {
		return empty, errf(CodeConfig, "", "Keyset needs a database handle")
	}
	if p == nil {
		return empty, errf(CodeConfig, "", "Keyset needs a Paginator")
	}
	if err := clauseConflict(db); err != nil {
		return empty, err
	}

	plan, err := planKeyset(p, req, func(keys []sortKey) ([]resolvedKey, error) {
		var model T
		return bind(db, keys, &model, true)
	})
	if err != nil {
		return empty, err
	}
	flip := plan.flip()

	// Isolate our clauses from the caller's handle while keeping the
	// conditions they already put on it.
	tx := db.Session(&gorm.Session{})
	if plan.seek != nil {
		sql, args := seekPredicate(tx, plan.bound, plan.seek, flip)
		tx = tx.Where(sql, args...)
	}
	tx = applyOrder(tx, plan.bound, flip)

	rows := make([]T, 0, plan.limit+1)
	if err := tx.Limit(plan.limit + 1).Find(&rows).Error; err != nil {
		return empty, err
	}
	return pageOf(plan, rows)
}

// keysetPlan is a keyset request resolved against a row type, before any
// query runs. Keyset and KeysetPlan both build on it, so that the two cannot
// disagree about cursors or Meta.
type keysetPlan struct {
	keys  []sortKey
	bound []resolvedKey
	limit int
	dir   direction
	// seek holds the cursor row's values, parallel to bound. It is nil when
	// the request carries no cursor.
	seek []any
}

// planKeyset validates req and decodes its cursor. bindKeys locates the sort
// keys on the row type, which is the one step that differs between a GORM
// query and one the caller runs.
func planKeyset(p *Paginator, req Request, bindKeys func([]sortKey) ([]resolvedKey, error)) (keysetPlan, error) {
	limit, err := p.resolveLimit(req.Limit)
	if err != nil {
		return keysetPlan{}, err
	}
	keys, err := p.allow.resolve(req.Sort)
	if err != nil {
		return keysetPlan{}, err
	}
	bound, err := bindKeys(keys)
	if err != nil {
		return keysetPlan{}, err
	}

	plan := keysetPlan{keys: keys, bound: bound, limit: limit, dir: forward}
	if req.Cursor != "" {
		d, fields, err := decodeCursor(req.Cursor, keys)
		if err != nil {
			return keysetPlan{}, err
		}
		plan.dir = d
		plan.seek = make([]any, len(bound))
		for i, k := range bound {
			v, err := decodeValue(fields[keys[i].qualified()], k.field.FieldType)
			if err != nil {
				return keysetPlan{}, err
			}
			plan.seek[i] = v
		}
	}
	return plan, nil
}

// flip reports whether the query runs with every direction reversed. Paging
// backward runs the same query flipped, then reverses the rows back into
// display order.
func (p keysetPlan) flip() bool { return p.dir == backward }

// pageOf builds the response from the rows the query returned, in the order
// it returned them. It fetched one row beyond the limit, which tells us
// whether another page exists without a second query and without a count.
func pageOf[T any](plan keysetPlan, rows []T) (Page[T], error) {
	var empty Page[T]

	extra := len(rows) > plan.limit
	if extra {
		rows = rows[:plan.limit]
	}
	if plan.flip() {
		reverse(rows)
	}

	page := Page[T]{Data: rows, Meta: Meta{Limit: plan.limit}}
	if page.Data == nil {
		page.Data = []T{}
	}
	if len(rows) == 0 {
		return page, nil
	}

	// has_more and the cursors describe display order, not the direction this
	// particular request happened to travel in.
	hasMore, hasPrev := extra, plan.seek != nil
	if plan.flip() {
		// We came from a cursor that sits after this page, so a page follows.
		// The extra row is evidence of a page before this one instead.
		hasMore, hasPrev = true, extra
	}

	var err error
	page.Meta.HasMore = hasMore
	if hasMore {
		if page.Meta.NextCursor, err = cursorAt(plan.keys, plan.bound, forward, rows[len(rows)-1]); err != nil {
			return empty, err
		}
	}
	if hasPrev {
		if page.Meta.PrevCursor, err = cursorAt(plan.keys, plan.bound, backward, rows[0]); err != nil {
			return empty, err
		}
	}
	return page, nil
}

// cursorAt encodes the sort values of one row. keys and bound are parallel:
// keys supplies the declared names the cursor is keyed by, bound supplies the
// struct fields the values are read from.
func cursorAt[T any](keys []sortKey, bound []resolvedKey, dir direction, row T) (string, error) {
	rv := reflect.ValueOf(row)
	values := make(map[string]any, len(bound))
	for i, k := range bound {
		v, _ := k.field.ValueOf(context.Background(), rv)
		values[keys[i].qualified()] = v
	}
	return encodeCursor(keys, dir, values)
}

func reverse[T any](s []T) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}
