package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	inventoryDBTimeout = 2 * time.Second
	inventoryBodyLimit = 64 << 10
	inventoryPageSize  = 100
)

type inventoryItem struct {
	ID                   int64  `json:"id"`
	InventoryNumber      string `json:"inventory_number"`
	Name                 string `json:"name"`
	ConditionDescription string `json:"condition_description"`
	Usable               bool   `json:"usable"`
	Available            bool   `json:"available"`
}

type inventoryLoan struct {
	ID                int64      `json:"id"`
	ItemID            int64      `json:"item_id"`
	RecipientID       int64      `json:"recipient_id"`
	IssuedAt          time.Time  `json:"issued_at"`
	DueAt             time.Time  `json:"due_at"`
	IssuedCondition   string     `json:"issued_condition"`
	ReturnedAt        *time.Time `json:"returned_at"`
	ReturnedCondition *string    `json:"returned_condition"`
	ReturnedUsable    *bool      `json:"returned_usable"`
}

type inventoryCondition struct {
	ConditionDescription string `json:"condition_description"`
	Usable               *bool  `json:"usable"`
}

type inventoryCreateItem struct {
	InventoryNumber string `json:"inventory_number"`
	Name            string `json:"name"`
	inventoryCondition
}

type inventoryIssueLoan struct {
	ItemID      int64     `json:"item_id"`
	RecipientID int64     `json:"recipient_id"`
	DueAt       time.Time `json:"due_at"`
}

const inventoryItemFields = `i.id, i.inventory_number, i.name, i.condition_description, i.usable,
	i.usable AND NOT EXISTS (SELECT 1 FROM inventory_loans l WHERE l.item_id = i.id AND l.returned_at IS NULL)`

const inventoryLoanFields = `id, item_id, recipient_id, issued_at, due_at, issued_condition,
	returned_at, returned_condition, returned_usable`

type inventoryService struct {
	pool *pgxpool.Pool
}

func registerInventoryRoutes(mux *http.ServeMux, pool *pgxpool.Pool, require func(bool, http.HandlerFunc) http.HandlerFunc) {
	service := inventoryService{pool: pool}
	mux.HandleFunc("GET /items", require(false, service.listItems))
	mux.HandleFunc("POST /items", require(true, service.createItem))
	mux.HandleFunc("PATCH /items/{id}", require(true, service.updateItem))
	mux.HandleFunc("GET /loans", require(false, service.listLoans))
	mux.HandleFunc("GET /loans/{id}", require(false, service.getLoan))
	mux.HandleFunc("POST /loans", require(true, service.issueLoan))
	mux.HandleFunc("POST /loans/{id}/return", require(true, service.returnLoan))
}

func (s inventoryService) listItems(w http.ResponseWriter, r *http.Request) {
	after, _, ok := inventoryListQuery(w, r, false)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT `+inventoryItemFields+
		` FROM inventory_items i WHERE i.id > $1 ORDER BY i.id LIMIT $2`, after, inventoryPageSize)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[inventoryItem])
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusOK, items)
}

func (s inventoryService) createItem(w http.ResponseWriter, r *http.Request) {
	var input inventoryCreateItem
	if !inventoryDecode(w, r, &input) {
		return
	}
	if !inventoryTextValid(input.InventoryNumber, 64) || !inventoryTextValid(input.Name, 200) || !input.valid() {
		inventoryError(w, http.StatusBadRequest, "invalid item")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `INSERT INTO inventory_items (inventory_number, name, condition_description, usable)
		VALUES ($1, $2, $3, $4) RETURNING id, inventory_number, name, condition_description, usable, usable`,
		input.InventoryNumber, input.Name, input.ConditionDescription, *input.Usable)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	item, err := pgx.CollectOneRow(rows, pgx.RowToStructByPos[inventoryItem])
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusCreated, item)
}

func (s inventoryService) updateItem(w http.ResponseWriter, r *http.Request) {
	id, ok := inventoryPathID(w, r)
	if !ok {
		return
	}
	var input inventoryCondition
	if !inventoryDecode(w, r, &input) {
		return
	}
	if !input.valid() {
		inventoryError(w, http.StatusBadRequest, "invalid condition")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)

	if _, _, err := inventoryLockItem(ctx, tx, id); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	rows, err := tx.Query(ctx, `UPDATE inventory_items i SET condition_description = $2, usable = $3
		WHERE id = $1 RETURNING `+inventoryItemFields, id, input.ConditionDescription, *input.Usable)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	item, err := pgx.CollectOneRow(rows, pgx.RowToStructByPos[inventoryItem])
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusOK, item)
}

func (s inventoryService) listLoans(w http.ResponseWriter, r *http.Request) {
	after, recipient, ok := inventoryListQuery(w, r, true)
	if !ok {
		return
	}
	accountID, staff := requestAccount(r)
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT `+inventoryLoanFields+` FROM inventory_loans
		WHERE id > $1 AND ($2 OR recipient_id = $3) AND ($4::bigint IS NULL OR recipient_id = $4)
		ORDER BY id LIMIT $5`, after, staff, accountID, recipient, inventoryPageSize)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	loans, err := pgx.CollectRows(rows, inventoryLoanFromRow)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusOK, loans)
}

func (s inventoryService) getLoan(w http.ResponseWriter, r *http.Request) {
	id, ok := inventoryPathID(w, r)
	if !ok {
		return
	}
	accountID, staff := requestAccount(r)
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT `+inventoryLoanFields+
		` FROM inventory_loans WHERE id = $1 AND ($2 OR recipient_id = $3)`, id, staff, accountID)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	loan, err := pgx.CollectOneRow(rows, inventoryLoanFromRow)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusOK, loan)
}

func (s inventoryService) issueLoan(w http.ResponseWriter, r *http.Request) {
	var input inventoryIssueLoan
	if !inventoryDecode(w, r, &input) {
		return
	}
	if !input.valid(time.Now()) {
		inventoryError(w, http.StatusBadRequest, "invalid issue request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)

	condition, usable, err := inventoryLockItem(ctx, tx, input.ItemID)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	var active bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory_loans WHERE item_id = $1 AND returned_at IS NULL)`,
		input.ItemID).Scan(&active)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	if !usable || active {
		inventoryError(w, http.StatusConflict, "item is unavailable")
		return
	}
	rows, err := tx.Query(ctx, `INSERT INTO inventory_loans (item_id, recipient_id, due_at, issued_condition)
		VALUES ($1, $2, $3, $4) RETURNING `+inventoryLoanFields, input.ItemID, input.RecipientID, input.DueAt, condition)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	loan, err := pgx.CollectOneRow(rows, inventoryLoanFromRow)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusCreated, loan)
}

func (s inventoryService) returnLoan(w http.ResponseWriter, r *http.Request) {
	id, ok := inventoryPathID(w, r)
	if !ok {
		return
	}
	var input inventoryCondition
	if !inventoryDecode(w, r, &input) {
		return
	}
	if !input.valid() {
		inventoryError(w, http.StatusBadRequest, "invalid condition")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryDBTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	defer tx.Rollback(ctx)

	// Look up the immutable item ID before locking. All writers lock the item first.
	var itemID int64
	if err := tx.QueryRow(ctx, `SELECT item_id FROM inventory_loans WHERE id = $1`, id).Scan(&itemID); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	if _, _, err := inventoryLockItem(ctx, tx, itemID); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	rows, err := tx.Query(ctx, `UPDATE inventory_loans
		SET returned_at = GREATEST(clock_timestamp(), issued_at), returned_condition = $2, returned_usable = $3
		WHERE id = $1 AND item_id = $4 AND returned_at IS NULL RETURNING `+inventoryLoanFields,
		id, input.ConditionDescription, *input.Usable, itemID)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	loan, err := pgx.CollectOneRow(rows, inventoryLoanFromRow)
	if errors.Is(err, pgx.ErrNoRows) {
		inventoryError(w, http.StatusConflict, "loan is already returned")
		return
	}
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	_, err = tx.Exec(ctx, `UPDATE inventory_items SET condition_description = $2, usable = $3 WHERE id = $1`,
		itemID, input.ConditionDescription, *input.Usable)
	if err != nil {
		inventoryDBError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		inventoryDBError(w, r, err)
		return
	}
	inventoryJSON(w, http.StatusOK, loan)
}

func inventoryLockItem(ctx context.Context, tx pgx.Tx, id int64) (condition string, usable bool, err error) {
	err = tx.QueryRow(ctx, `SELECT condition_description, usable FROM inventory_items WHERE id = $1 FOR UPDATE`, id).
		Scan(&condition, &usable)
	return
}

func inventoryLoanFromRow(row pgx.CollectableRow) (inventoryLoan, error) {
	loan, err := pgx.RowToStructByPos[inventoryLoan](row)
	if err != nil {
		return inventoryLoan{}, err
	}
	loan.IssuedAt = loan.IssuedAt.UTC()
	loan.DueAt = loan.DueAt.UTC()
	if loan.ReturnedAt != nil {
		returnedAt := loan.ReturnedAt.UTC()
		loan.ReturnedAt = &returnedAt
	}
	return loan, nil
}

func inventoryTextValid(value string, maxLength int) bool {
	return strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= maxLength &&
		!strings.ContainsRune(value, 0)
}

func (input inventoryCondition) valid() bool {
	return inventoryTextValid(input.ConditionDescription, 1000) && input.Usable != nil
}

func (input inventoryIssueLoan) valid(now time.Time) bool {
	year := input.DueAt.UTC().Year()
	return input.ItemID > 0 && input.RecipientID > 0 && input.DueAt.After(now) &&
		year >= 0 && year <= 9999
}

func inventoryDecode(w http.ResponseWriter, r *http.Request, destination any) bool {
	if r.ContentLength > inventoryBodyLimit {
		inventoryError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, inventoryBodyLimit))
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		inventoryError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return false
	}
	if err != nil || !utf8.Valid(body) {
		inventoryError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		inventoryError(w, http.StatusUnsupportedMediaType, "application/json required")
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil || decoder.Decode(new(any)) != io.EOF {
		inventoryError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func inventoryPathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 63)
	if err != nil || id == 0 {
		inventoryError(w, http.StatusBadRequest, "invalid ID")
		return 0, false
	}
	return int64(id), true
}

func inventoryListQuery(w http.ResponseWriter, r *http.Request, withRecipient bool) (int64, *int64, bool) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		inventoryError(w, http.StatusBadRequest, "invalid query")
		return 0, nil, false
	}
	var after int64
	var recipient *int64
	for name, entries := range values {
		if len(entries) != 1 || (name != "after" && !(withRecipient && name == "recipient_id")) {
			inventoryError(w, http.StatusBadRequest, "invalid query")
			return 0, nil, false
		}
		value, err := strconv.ParseUint(entries[0], 10, 63)
		if err != nil || value == 0 {
			inventoryError(w, http.StatusBadRequest, "invalid query")
			return 0, nil, false
		}
		id := int64(value)
		if name == "after" {
			after = id
		} else {
			recipient = &id
		}
	}
	return after, recipient, true
}

func inventoryDBError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		inventoryError(w, http.StatusNotFound, "not found")
		return
	}
	var databaseError *pgconn.PgError
	if errors.As(err, &databaseError) {
		switch databaseError.ConstraintName {
		case "inventory_items_inventory_number_key":
			inventoryError(w, http.StatusConflict, "inventory number already exists")
			return
		case "inventory_loans_one_active":
			inventoryError(w, http.StatusConflict, "item is unavailable")
			return
		case "inventory_loans_recipient_id_fkey":
			inventoryError(w, http.StatusNotFound, "not found")
			return
		case "inventory_loans_due_after_issue":
			inventoryError(w, http.StatusBadRequest, "invalid due date")
			return
		}
	}
	log.Printf("%s: inventory database operation failed", r.Pattern)
	inventoryError(w, http.StatusServiceUnavailable, "unavailable")
}

func inventoryError(w http.ResponseWriter, status int, message string) {
	inventoryJSON(w, status, struct {
		Error string `json:"error"`
	}{Error: message})
}

func inventoryJSON(w http.ResponseWriter, status int, body any) {
	var encoded bytes.Buffer
	if err := json.NewEncoder(&encoded).Encode(body); err != nil {
		log.Print("inventory response encoding failed")
		status = http.StatusInternalServerError
		encoded.Reset()
		encoded.WriteString("{\"error\":\"internal server error\"}\n")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write(encoded.Bytes())
}
