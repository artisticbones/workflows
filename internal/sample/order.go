package sample

import (
	"context"
	"errors"
)

var (
	ErrInvalidQty   = errors.New("quantity must be greater than 0")
	ErrOutOfStock   = errors.New("insufficient stock")
	ErrRepoFailure  = errors.New("repository failure")
)

// InventoryChecker defines the external dependency boundary for unit testing.
type InventoryChecker interface {
	HasStock(ctx context.Context, sku string, qty int) (bool, error)
}

// OrderService handles order creation business logic.
type OrderService struct {
	inventory InventoryChecker
}

// NewOrderService constructs an OrderService with its dependencies injected.
func NewOrderService(inventory InventoryChecker) *OrderService {
	return &OrderService{inventory: inventory}
}

// CreateOrder validates input and checks stock before accepting an order.
func (s *OrderService) CreateOrder(ctx context.Context, sku string, qty int) error {
	if qty <= 0 {
		return ErrInvalidQty
	}
	ok, err := s.inventory.HasStock(ctx, sku, qty)
	if err != nil {
		return ErrRepoFailure
	}
	if !ok {
		return ErrOutOfStock
	}
	return nil
}
