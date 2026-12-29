// Package treasury is the S2S client for treasury-api, which owns the money. logistics keeps no
// amounts: the costs of a vehicle live on its cost centre there.
package treasury

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// ErrNotConfigured means that no treasury URL or key is set.
var ErrNotConfigured = errors.New("treasury client not configured")

// Refusal is a request treasury answered with a reason the user can act on (4xx).
type Refusal struct {
	Status  int
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Client calls treasury-api with the shared INTERNAL_SERVICE_KEY.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

// NewClient builds the client.
func NewClient(baseURL, apiKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &Client{baseURL: baseURL, apiKey: apiKey, http: &http.Client{Timeout: timeout}}
}

// CostCentre names the cost centre of a record owned here. Ref never changes; code and name follow
// the record, and treasury opens the cost centre when it has none for the ref yet.
type CostCentre struct {
	Ref  string `json:"ref"`
	Code string `json:"code"`
	Name string `json:"name"`
}

// Cost is an expense that has been paid. SourceRefID makes it safe to send twice.
type Cost struct {
	SourceService     string         `json:"source_service"`
	SourceRefID       uuid.UUID      `json:"source_reference_id"`
	CostCentre        CostCentre     `json:"cost_center"`
	CategoryCode      string         `json:"category_code"`
	Description       string         `json:"description"`
	Amount            string         `json:"amount"`
	ExpenseDate       string         `json:"expense_date"` // YYYY-MM-DD
	PaidFromAccountID uuid.UUID      `json:"paid_from_account_id"`
	OutletID          *uuid.UUID     `json:"outlet_id,omitempty"`
	SubmittedBy       string         `json:"submitted_by,omitempty"`
	Metadata          map[string]any `json:"metadata,omitempty"`
}

// Expense is one entry of a cost centre.
type Expense struct {
	ID            uuid.UUID      `json:"id"`
	ExpenseNumber string         `json:"expense_number"`
	ExpenseDate   time.Time      `json:"expense_date"`
	Description   string         `json:"description"`
	CategoryName  string         `json:"category_name,omitempty"`
	Amount        string         `json:"amount"`
	Currency      string         `json:"currency"`
	Status        string         `json:"status"`
	ReceiptURL    string         `json:"receipt_url,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

// Costs is what a cost centre has cost in a period. The totals come from the ledger, so bills and
// journals booked on the cost centre in treasury count too; Expenses lists the latest expenses.
type Costs struct {
	Total      string `json:"total"`
	Currency   string `json:"currency"`
	ByCategory []struct {
		Name   string `json:"name"`
		Amount string `json:"amount"`
	} `json:"by_category"`
	ByMonth []struct {
		Month  string `json:"month"`
		Amount string `json:"amount"`
	} `json:"by_month"`
	Expenses []Expense `json:"expenses"`
}

// Account is a bank, till or cash account money can be paid from.
type Account struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"account_name"`
	Type string    `json:"account_type"`
}

// CostCentreCosts reads what the cost centre of ref cost from from to to (both included).
func (c *Client) CostCentreCosts(ctx context.Context, tenantID uuid.UUID, ref string, from, to time.Time) (*Costs, error) {
	q := url.Values{"ref": {ref}, "from": {from.Format(time.DateOnly)}, "to": {to.Format(time.DateOnly)}}
	var out Costs
	if err := c.do(ctx, http.MethodGet, tenantID, "/cost-centers/costs?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RecordCost books a paid cost.
func (c *Client) RecordCost(ctx context.Context, tenantID uuid.UUID, in Cost) error {
	return c.do(ctx, http.MethodPost, tenantID, "/expenses", in, nil)
}

// PayingAccounts lists the accounts a cost can be paid from.
func (c *Client) PayingAccounts(ctx context.Context, tenantID uuid.UUID) ([]Account, error) {
	var out struct {
		Accounts []Account `json:"bank_accounts"`
	}
	err := c.do(ctx, http.MethodGet, tenantID, "/bank-accounts", nil, &out)
	return out.Accounts, err
}

func (c *Client) do(ctx context.Context, method string, tenantID uuid.UUID, path string, in, out any) error {
	if c == nil || c.baseURL == "" || c.apiKey == "" {
		return ErrNotConfigured
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("treasury: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/api/v1/s2s/"+tenantID.String()+path, body)
	if err != nil {
		return fmt.Errorf("treasury: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("treasury: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("treasury: %w", err)
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity {
		var refused struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &refused) == nil && refused.Error != "" {
			return &Refusal{Status: resp.StatusCode, Message: refused.Error}
		}
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("treasury: %s %s answered %d", method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("treasury: decode: %w", err)
	}
	return nil
}
