package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInventoryRequestValidation(t *testing.T) {
	mux := http.NewServeMux()
	registerInventoryRoutes(mux, nil, func(_ bool, handler http.HandlerFunc) http.HandlerFunc { return handler })
	for _, tt := range []struct {
		name, method, path, body string
		status                   int
	}{
		{"missing condition", "POST", "/items", `{"inventory_number":"N-1","name":"Chair","usable":true}`, 400},
		{"missing usability", "PATCH", "/items/1", `{"condition_description":"Ready"}`, 400},
		{"invalid ID", "PATCH", "/items/0", `{"condition_description":"Ready","usable":true}`, 400},
		{"negative recipient", "POST", "/loans", `{"item_id":1,"recipient_id":-2,"due_at":"2099-01-01T00:00:00Z"}`, 400},
		{"past date", "POST", "/loans", `{"item_id":1,"recipient_id":2,"due_at":"2000-01-01T00:00:00Z"}`, 400},
		{"unknown field", "POST", "/loans/1/return", `{"condition_description":"Ready","usable":true,"note":"Extra"}`, 400},
		{"trailing body", "PATCH", "/items/1", `{"condition_description":"Ready","usable":true}{}`, 400},
		{"body limit", "POST", "/items", strings.Repeat(" ", inventoryBodyLimit+1), 413},
		{"invalid page", "GET", "/items?after=-1", "", 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := inventoryTestRequest(mux, tt.method, tt.path, "", tt.body)
			if response.Code != tt.status {
				t.Fatalf("got status %d, want %d", response.Code, tt.status)
			}
		})
	}
}

func TestInventoryIssueDateValidation(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		due  time.Time
		ok   bool
	}{
		{"past date", now.Add(-time.Hour), false},
		{"current date", now, false},
		{"future date", now.Add(time.Hour), true},
		{"last supported year", time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC), true},
		{"next year outside range", time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := inventoryIssueLoan{ItemID: 1, RecipientID: 2, DueAt: tt.due}
			if got := input.valid(now); got != tt.ok {
				t.Fatalf("date validation returned %t, want %t", got, tt.ok)
			}
		})
	}
}

func TestInventoryJSONEncodingFailure(t *testing.T) {
	response := httptest.NewRecorder()
	inventoryJSON(response, http.StatusCreated, make(chan string))

	var body map[string]string
	if response.Code != http.StatusInternalServerError ||
		json.Unmarshal(response.Body.Bytes(), &body) != nil ||
		body["error"] != "internal server error" {
		t.Fatalf("expected a JSON internal error, got %d %q", response.Code, response.Body.String())
	}
}

func TestInventoryPostgresLifecycle(t *testing.T) {
	t.Setenv("INVENTORY_DEMO_BOOTSTRAP", "")
	pool := inventoryTestPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	handler, err := newApplicationHandler(pool)
	if err != nil {
		t.Fatal("could not initialize inventory handler")
	}

	prepareAccount := func(login string, staff bool) (int64, string) {
		t.Helper()
		const password = "public-test-fixture-password"
		salt := authRandom(authSaltSize)
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO inventory_accounts (login, staff, password_salt, password_hash)
			VALUES ($1, $2, $3, $4) RETURNING id`, login, staff, salt, authPasswordHash(password, salt)).Scan(&id); err != nil {
			t.Fatal("could not write fixture account")
		}
		return id, inventoryTestLogin(t, handler, login, password)
	}
	_, staffToken := prepareAccount("fixture.staff", true)
	recipientID, recipientToken := prepareAccount("fixture.member", false)
	_, anotherMemberToken := prepareAccount("fixture.another", false)

	const create = `{"inventory_number":"FIXTURE-A","name":"Board game","condition_description":"All pieces included","usable":true}`
	inventoryExpect(t, handler, http.StatusUnauthorized, "GET", "/items", "", "")
	inventoryExpect(t, handler, http.StatusForbidden, "POST", "/items", recipientToken, create)
	response := inventoryExpect(t, handler, http.StatusCreated, "POST", "/items", staffToken, create)
	var item inventoryItem
	if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil || item.ID < 1 || !item.Available {
		t.Fatal("new item is missing or unavailable")
	}
	// Recheck the two boolean payloads reported by ZAP against stored state.
	// Both must remain distinct literal inventory numbers.
	for _, number := range []string{"DAST-001 AND 1=1 -- ", "DAST-001 AND 1=2 -- "} {
		body, err := json.Marshal(map[string]any{
			"inventory_number":      number,
			"name":                  "Scanner recheck",
			"condition_description": "Test fixture",
			"usable":                true,
		})
		if err != nil {
			t.Fatal(err)
		}
		response := inventoryExpect(t, handler, http.StatusCreated, "POST", "/items", staffToken, string(body))
		var created inventoryItem
		if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := pool.QueryRow(ctx, `SELECT inventory_number FROM inventory_items WHERE id = $1`, created.ID).Scan(&stored); err != nil || stored != number {
			t.Fatalf("scanner payload was not stored literally: %q, %v", stored, err)
		}
	}
	itemPath := fmt.Sprintf("/items/%d", item.ID)
	itemIs := func(condition string, usable, available bool) {
		t.Helper()
		response := inventoryExpect(t, handler, http.StatusOK, "GET", "/items", recipientToken, "")
		var items []inventoryItem
		if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatal("could not read catalogue response")
		}
		for _, current := range items {
			if current.ID == item.ID {
				if current.ConditionDescription != condition || current.Usable != usable || current.Available != available {
					t.Fatalf("unexpected item state: %+v", current)
				}
				return
			}
		}
		t.Fatal("fixture item missing from catalogue")
	}

	due := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second).Format(time.RFC3339)
	issue := fmt.Sprintf(`{"item_id":%d,"recipient_id":%d,"due_at":%q}`, item.ID, recipientID, due)
	start := make(chan struct{})
	attempts := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			attempts <- inventoryTestRequest(handler, "POST", "/loans", staffToken, issue)
		}()
	}
	close(start)
	first, second := <-attempts, <-attempts
	statuses := []int{first.Code, second.Code}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusCreated, http.StatusConflict}) {
		t.Fatalf("concurrent issue returned %v", statuses)
	}
	if second.Code == http.StatusCreated {
		first = second
	}
	var loan inventoryLoan
	if err := json.Unmarshal(first.Body.Bytes(), &loan); err != nil || loan.ID < 1 ||
		loan.IssuedCondition != item.ConditionDescription || loan.RecipientID != recipientID ||
		loan.DueAt.Format(time.RFC3339) != due || loan.IssuedAt.Location() != time.UTC {
		t.Fatal("issue did not return the expected condition, recipient, and UTC timestamps")
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM inventory_loans WHERE item_id = $1 AND returned_at IS NULL`,
		item.ID).Scan(&active); err != nil || active != 1 {
		t.Fatalf("want exactly one active loan, got %d", active)
	}
	loanPath := fmt.Sprintf("/loans/%d", loan.ID)
	inventoryExpect(t, handler, http.StatusOK, "GET", loanPath, recipientToken, "")
	inventoryExpect(t, handler, http.StatusOK, "GET", loanPath, staffToken, "")
	hiddenLoan := inventoryExpect(t, handler, http.StatusNotFound, "GET", loanPath, anotherMemberToken, "")
	missingLoan := inventoryExpect(t, handler, http.StatusNotFound, "GET", "/loans/9223372036854775807", anotherMemberToken, "")
	if hiddenLoan.Body.String() != missingLoan.Body.String() {
		t.Fatal("the response must not reveal whether someone else's loan exists")
	}
	for _, path := range []string{"/loans", fmt.Sprintf("/loans?recipient_id=%d", recipientID)} {
		otherLoans := inventoryExpect(t, handler, http.StatusOK, "GET", path, anotherMemberToken, "")
		var visibleLoans []inventoryLoan
		if err := json.Unmarshal(otherLoans.Body.Bytes(), &visibleLoans); err != nil || len(visibleLoans) != 0 {
			t.Fatal("an unrelated member must see an empty loan history")
		}
	}
	inventoryExpect(t, handler, http.StatusForbidden, "PATCH", itemPath, recipientToken, `{"condition_description":"Reviewed","usable":true}`)
	inventoryExpect(t, handler, http.StatusForbidden, "POST", "/loans", recipientToken, issue)
	inventoryExpect(t, handler, http.StatusForbidden, "POST", loanPath+"/return", recipientToken, `{"condition_description":"Reviewed","usable":true}`)
	itemIs(item.ConditionDescription, true, false)

	const failedReturn = `{"condition_description":"Fixture rejects this write","usable":false}`
	if _, err := pool.Exec(ctx, `ALTER TABLE inventory_items ADD CONSTRAINT fixture_return_write
		CHECK (condition_description <> 'Fixture rejects this write')`); err != nil {
		t.Fatal("could not set up a controlled database write failure")
	}
	beforeFailure := inventoryExpect(t, handler, http.StatusOK, "GET", loanPath, recipientToken, "").Body.String()
	inventoryExpect(t, handler, http.StatusServiceUnavailable, "POST", loanPath+"/return", staffToken, failedReturn)
	afterFailure := inventoryExpect(t, handler, http.StatusOK, "GET", loanPath, recipientToken, "").Body.String()
	if beforeFailure != afterFailure {
		t.Fatal("a failed item update must roll back completion of the loan")
	}
	itemIs(item.ConditionDescription, true, false)

	const damaged = `{"condition_description":"Missing pieces","usable":false}`
	response = inventoryExpect(t, handler, http.StatusOK, "POST", loanPath+"/return", staffToken, damaged)
	var returned inventoryLoan
	if err := json.Unmarshal(response.Body.Bytes(), &returned); err != nil || returned.ReturnedAt == nil ||
		returned.ReturnedAt.Before(returned.IssuedAt) || returned.ReturnedCondition == nil ||
		*returned.ReturnedCondition != "Missing pieces" || returned.ReturnedUsable == nil || *returned.ReturnedUsable {
		t.Fatal("return did not record time and condition")
	}
	itemIs("Missing pieces", false, false)
	inventoryExpect(t, handler, http.StatusConflict, "POST", "/loans", staffToken, issue)

	const repaired = `{"condition_description":"Repaired","usable":true}`
	inventoryExpect(t, handler, http.StatusOK, "PATCH", itemPath, staffToken, repaired)
	itemIs("Repaired", true, true)
	inventoryExpect(t, handler, http.StatusCreated, "POST", "/loans", staffToken, issue)
	inventoryExpect(t, handler, http.StatusOK, "PATCH", itemPath, staffToken, repaired)
	itemIs("Repaired", true, false)
	inventoryExpect(t, handler, http.StatusConflict, "POST", "/loans", staffToken, issue)

	history := inventoryExpect(t, handler, http.StatusOK, "GET", "/loans", recipientToken, "").Body.String()
	var loans []inventoryLoan
	if err := json.Unmarshal([]byte(history), &loans); err != nil || len(loans) != 2 ||
		loans[0].ID != loan.ID || loans[0].ReturnedAt == nil || loans[1].ReturnedAt != nil {
		t.Fatal("member history must include both completed and active loans")
	}
	inventoryExpect(t, handler, http.StatusConflict, "POST", loanPath+"/return", staffToken, damaged)
	inventoryExpect(t, handler, http.StatusConflict, "POST", loanPath+"/return", staffToken, repaired)
	if got := inventoryExpect(t, handler, http.StatusOK, "GET", "/loans", recipientToken, "").Body.String(); got != history {
		t.Fatal("repeated return changed loan history")
	}
	itemIs("Repaired", true, false)

	handler, err = newApplicationHandler(pool)
	if err != nil {
		t.Fatal("could not initialize a new handler against the same database")
	}
	if got := inventoryExpect(t, handler, http.StatusOK, "GET", "/loans", recipientToken, "").Body.String(); got != history {
		t.Fatal("history changed after creating a new handler")
	}

	t.Run("issue and mark unusable", func(t *testing.T) {
		const create = `{"inventory_number":"FIXTURE-B","name":"Chair","condition_description":"Ready","usable":true}`
		response := inventoryExpect(t, handler, http.StatusCreated, "POST", "/items", staffToken, create)
		var item inventoryItem
		if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil || item.ID < 1 {
			t.Fatal("new item is missing")
		}
		itemPath := fmt.Sprintf("/items/%d", item.ID)
		issue := fmt.Sprintf(`{"item_id":%d,"recipient_id":%d,"due_at":%q}`, item.ID, recipientID, due)
		const needsRepair = `{"condition_description":"Needs repair","usable":false}`

		start := make(chan struct{})
		issued, updated := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() {
			<-start
			issued <- inventoryTestRequest(handler, "POST", "/loans", staffToken, issue)
		}()
		go func() {
			<-start
			updated <- inventoryTestRequest(handler, "PATCH", itemPath, staffToken, needsRepair)
		}()
		close(start)
		issueResponse, updateResponse := <-issued, <-updated
		if updateResponse.Code != http.StatusOK {
			t.Fatalf("usability update returned %d", updateResponse.Code)
		}
		var state inventoryItem
		if err := json.Unmarshal(updateResponse.Body.Bytes(), &state); err != nil ||
			state.ID != item.ID || state.Usable || state.Available || state.ConditionDescription != "Needs repair" {
			t.Fatal("update did not mark the item unusable")
		}
		rows, err := pool.Query(ctx, `SELECT issued_condition FROM inventory_loans WHERE item_id = $1`, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		conditions, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		switch issueResponse.Code {
		case http.StatusCreated:
			if !slices.Equal(conditions, []string{"Ready"}) {
				t.Fatal("a completed issue must preserve the condition before the update")
			}
		case http.StatusConflict:
			if len(conditions) != 0 {
				t.Fatal("a refused issue must leave no loan")
			}
		default:
			t.Fatalf("issue returned %d", issueResponse.Code)
		}
		inventoryExpect(t, handler, http.StatusConflict, "POST", "/loans", staffToken, issue)
	})
}

func TestInventoryPostgresDemoBootstrapAndScopedLists(t *testing.T) {
	pool := inventoryTestPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const staffPassword = "fixture-demo-staff"
	const memberAPassword = "fixture-demo-member-a"
	const memberBPassword = "fixture-demo-member-b"
	t.Setenv("INVENTORY_DEMO_BOOTSTRAP", "1")
	t.Setenv("INVENTORY_DEMO_STAFF_PASSWORD", staffPassword)
	t.Setenv("INVENTORY_DEMO_MEMBER_A_PASSWORD", memberAPassword)
	t.Setenv("INVENTORY_DEMO_MEMBER_B_PASSWORD", memberBPassword)

	handler, err := newApplicationHandler(pool)
	if err != nil {
		t.Fatal(err)
	}
	staffToken := inventoryTestLogin(t, handler, "staff", staffPassword)
	const name = "Children's board game"
	const create = `{"inventory_number":"FIXTURE-DEMO","name":"Children's board game","condition_description":"Complete","usable":true}`
	response := inventoryExpect(t, handler, http.StatusCreated, "POST", "/items", staffToken, create)
	var item inventoryItem
	if err := json.Unmarshal(response.Body.Bytes(), &item); err != nil || item.ID < 1 || item.Name != name {
		t.Fatal("item name did not round-trip as literal text")
	}

	due := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	owners := []struct {
		login    string
		password string
		itemID   int64
		loan     inventoryLoan
	}{
		{login: "member-a", password: memberAPassword, itemID: item.ID},
		{login: "member-b", password: memberBPassword},
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM inventory_items WHERE inventory_number = $1`,
		"DEMO-001").Scan(&owners[1].itemID); err != nil {
		t.Fatal(err)
	}
	for i := range owners {
		owner := &owners[i]
		var accountID int64
		if err := pool.QueryRow(ctx, `SELECT id FROM inventory_accounts WHERE login = $1`,
			owner.login).Scan(&accountID); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"item_id":%d,"recipient_id":%d,"due_at":%q}`, owner.itemID, accountID, due)
		response := inventoryExpect(t, handler, http.StatusCreated, "POST", "/loans", staffToken, body)
		if err := json.Unmarshal(response.Body.Bytes(), &owner.loan); err != nil ||
			owner.loan.ID < 1 || owner.loan.ItemID != owner.itemID || owner.loan.RecipientID != accountID {
			t.Fatalf("unexpected loan for %s", owner.login)
		}
	}

	handler, err = newApplicationHandler(pool)
	if err != nil {
		t.Fatal("demo reinitialization with the same configuration failed", err)
	}
	staffToken = inventoryTestLogin(t, handler, "staff", staffPassword)
	expectLoans := func(path, token string, want ...inventoryLoan) {
		t.Helper()
		response := inventoryExpect(t, handler, http.StatusOK, "GET", path, token, "")
		var got []inventoryLoan
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil ||
			!slices.EqualFunc(got, want, func(a, b inventoryLoan) bool {
				return a.ID == b.ID && a.RecipientID == b.RecipientID && a.ItemID == b.ItemID
			}) {
			t.Fatalf("unexpected visible loans for %s", path)
		}
	}
	expectLoans("/loans", staffToken, owners[0].loan, owners[1].loan)
	for i, owner := range owners {
		token := inventoryTestLogin(t, handler, owner.login, owner.password)
		expectLoans("/loans", token, owner.loan)
		ownFilter := fmt.Sprintf("/loans?recipient_id=%d", owner.loan.RecipientID)
		expectLoans(ownFilter, staffToken, owner.loan)
		otherFilter := fmt.Sprintf("/loans?recipient_id=%d", owners[1-i].loan.RecipientID)
		expectLoans(otherFilter, token)
	}
	response = inventoryExpect(t, handler, http.StatusOK, "GET", "/items", staffToken, "")
	var items []inventoryItem
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil ||
		!slices.ContainsFunc(items, func(current inventoryItem) bool {
			return current.ID == item.ID && current.Name == name
		}) {
		t.Fatal("literal item name did not persist across handler reinitialization")
	}
}

func inventoryTestPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("INVENTORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set INVENTORY_TEST_DATABASE_URL to run the test against a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	t.Cleanup(func() { base.Close(context.Background()) })
	schema := pgx.Identifier{fmt.Sprintf("inventory_test_%x", authRandom(12))}.Sanitize()
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("could not create isolated test schema")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := base.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("could not drop isolated test schema")
		}
	})
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("could not configure test pool")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("could not start test pool")
	}
	t.Cleanup(pool.Close)
	for _, name := range []string{"accounts.sql", "schema.sql", "seed.sql"} {
		script, err := os.ReadFile(filepath.Join("..", "..", "db", name))
		if err != nil {
			t.Fatalf("could not read %s", name)
		}
		if _, err := pool.Exec(ctx, string(script)); err != nil {
			t.Fatalf("could not apply %s: %v", name, err)
		}
	}
	return pool
}

func inventoryTestRequest(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func inventoryTestLogin(t *testing.T, handler http.Handler, login, password string) string {
	t.Helper()
	body := fmt.Sprintf(`{"login":%q,"password":%q}`, login, password)
	response := inventoryExpect(t, handler, http.StatusOK, "POST", "/login", "", body)
	var session authLoginResponse
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil || session.Token == "" {
		t.Fatal("login did not return a session")
	}
	return session.Token
}

func inventoryExpect(t *testing.T, handler http.Handler, status int, method, path, token, data string) *httptest.ResponseRecorder {
	t.Helper()
	response := inventoryTestRequest(handler, method, path, token, data)
	if response.Code != status {
		t.Fatalf("%s %s: got status %d, want %d", method, path, response.Code, status)
	}
	return response
}
