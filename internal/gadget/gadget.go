package gadget

import (
	"context"
	"sync"
)

// Controller manages exposing and detaching the backing disk image as a USB Mass Storage
// device over the Raspberry Pi Zero 2 W's OTG data port.
type Controller interface {
	Attach(ctx context.Context) error
	Detach(ctx context.Context) error
	IsAttached() bool
	Name() string
}

// MockController simulates the USB gadget on Windows / non-Pi development hosts.
type MockController struct {
	mu       sync.Mutex
	attached bool
	name     string
}

func NewMockController(name string) *MockController {
	if name == "" {
		name = "mock-usb-gadget"
	}
	return &MockController{name: name}
}

func (m *MockController) Attach(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attached = true
	return nil
}

func (m *MockController) Detach(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attached = false
	return nil
}

func (m *MockController) IsAttached() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attached
}

func (m *MockController) Name() string {
	return m.name
}
