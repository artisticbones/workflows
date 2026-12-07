package sample

import (
	"context"
	"errors"
	"testing"
)

type mockInventory struct {
	hasStock bool
	err      error
}

func (m *mockInventory) HasStock(_ context.Context, _ string, _ int) (bool, error) {
	return m.hasStock, m.err
}

func TestOrderService_CreateOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		sku     string
		qty     int
		mock    mockInventory
		wantErr error
	}{
		{
			name:    "UT-01 normal order",
			sku:     "SKU-100",
			qty:     2,
			mock:    mockInventory{hasStock: true},
			wantErr: nil,
		},
		{
			name:    "UT-02 invalid quantity",
			sku:     "SKU-100",
			qty:     0,
			mock:    mockInventory{hasStock: true},
			wantErr: ErrInvalidQty,
		},
		{
			name:    "UT-03 out of stock",
			sku:     "SKU-100",
			qty:     5,
			mock:    mockInventory{hasStock: false},
			wantErr: ErrOutOfStock,
		},
		{
			name:    "UT-04 dependency failure",
			sku:     "SKU-100",
			qty:     1,
			mock:    mockInventory{err: errors.New("db timeout")},
			wantErr: ErrRepoFailure,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := NewOrderService(&tt.mock)
			err := svc.CreateOrder(context.Background(), tt.sku, tt.qty)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreateOrder() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
