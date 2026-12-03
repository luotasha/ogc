// Package router defines HTTP route registration and middleware chaining.
package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/xynogen/ogc/internal/client"
	"github.com/xynogen/ogc/internal/config"
)

// CircuitState represents the state of a circuit breaker.
type CircuitState int

const (
	CircuitClosed   CircuitState = iota // Normal operation
	CircuitHalfOpen                     // Testing if service recovered
	CircuitOpen                         // Failing fast, not attempting calls
)

// CircuitBreaker tracks failure rates and prevents calls to failing models.
type CircuitBreaker struct {
	mu               sync.Mutex
	state            CircuitState
	outcomes         []circuitOutcome
	lastFailureTime  time.Time
	threshold        int           // failures before opening circuit
	recoveryTimeout  time.Duration // how long to wait before half-open
	halfOpenMaxCalls int           // max test calls in half-open state
	halfOpenCalls    int
	cooldown         time.Duration
}

type circuitOutcome struct {
	at     time.Time
	failed bool
}

// NewCircuitBreaker creates a circuit breaker with default thresholds.
func NewCircuitBreaker(threshold int, recoveryTimeout time.Duration) *CircuitBreaker {
	return &CircuitBreaker{
		state:            CircuitClosed,
		threshold:        threshold,
		recoveryTimeout:  recoveryTimeout,
		halfOpenMaxCalls: 1,
		cooldown:         recoveryTimeout,
	}
}

// AllowRequest returns true if the circuit allows a request.
func (cb *CircuitBreaker) AllowRequest() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitClosed:
		return true
	case CircuitOpen:
		// Check if recovery timeout has elapsed
		if time.Since(cb.lastFailureTime) >= cb.cooldown {
			cb.state = CircuitHalfOpen
			cb.halfOpenCalls = 1
			return true
		}
		return false
	case CircuitHalfOpen:
		if cb.halfOpenCalls < cb.halfOpenMaxCalls {
			cb.halfOpenCalls++
			return true
		}
		return false
	}
	return false
}

// RecordSuccess records a successful call.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state != CircuitClosed {
		cb.state = CircuitClosed
		cb.outcomes = nil
		cb.halfOpenCalls = 0
		cb.cooldown = cb.recoveryTimeout
	}
	cb.addOutcomeLocked(false)
}

// RecordFailure records a failed call.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitHalfOpen:
		cb.state = CircuitOpen
		cb.halfOpenCalls = 0
		cb.cooldown = min(30*time.Second, cb.cooldown*2)
		cb.lastFailureTime = time.Now()
	case CircuitClosed:
		cb.addOutcomeLocked(true)
		failures := 0
		for _, o := range cb.outcomes {
			if o.failed {
				failures++
			}
		}
		if failures >= cb.threshold && failures*5 > len(cb.outcomes)*4 {
			cb.state = CircuitOpen
			cb.lastFailureTime = time.Now()
		}
	}
}

func (cb *CircuitBreaker) addOutcomeLocked(failed bool) {
	now := time.Now()
	i := 0
	for i < len(cb.outcomes) && now.Sub(cb.outcomes[i].at) > 10*time.Second {
		i++
	}
	cb.outcomes = append(cb.outcomes[i:], circuitOutcome{now, failed})
	if len(cb.outcomes) > 4096 {
		cb.outcomes = cb.outcomes[len(cb.outcomes)-4096:]
	}
}

// Wait briefly for a recovering circuit without blocking a canceled caller.
func (cb *CircuitBreaker) Wait(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if cb.AllowRequest() {
		return true
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-ticker.C:
			if cb.AllowRequest() {
				return true
			}
		}
	}
}

// RecordNeutral releases a probe without treating request-specific errors as an outage.
func (cb *CircuitBreaker) RecordNeutral() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == CircuitHalfOpen && cb.halfOpenCalls > 0 {
		cb.halfOpenCalls--
	}
}

// State returns the current circuit state.
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// FallbackResult contains the result of a fallback attempt.
type FallbackResult struct {
	ModelID     string
	Success     bool
	Error       error
	Attempted   int
	TotalModels int
}

// FallbackHandler manages model fallback with circuit breaker protection.
type FallbackHandler struct {
	logger          *slog.Logger
	circuitBreakers map[string]*CircuitBreaker
	cbThreshold     int
	cbTimeout       time.Duration
	mu              sync.Mutex
}

// NewFallbackHandler creates a new fallback handler with circuit breakers.
func NewFallbackHandler(logger *slog.Logger, cbThreshold int, cbTimeout time.Duration) *FallbackHandler {
	if logger == nil {
		logger = slog.Default()
	}
	if cbThreshold <= 0 {
		cbThreshold = 5
	}
	if cbTimeout <= 0 {
		cbTimeout = 5 * time.Second
	}

	return &FallbackHandler{
		logger:          logger,
		circuitBreakers: make(map[string]*CircuitBreaker),
		cbThreshold:     cbThreshold,
		cbTimeout:       cbTimeout,
	}
}

// getCircuitBreaker returns or creates a circuit breaker for a model.
func (h *FallbackHandler) getCircuitBreaker(modelID string) *CircuitBreaker {
	h.mu.Lock()
	defer h.mu.Unlock()

	cb, exists := h.circuitBreakers[modelID]
	if !exists {
		cb = NewCircuitBreaker(h.cbThreshold, h.cbTimeout)
		h.circuitBreakers[modelID] = cb
	}
	return cb
}

// ExecuteWithFallback tries models in sequence until one succeeds.
// Respects circuit breaker state to skip models that are failing repeatedly.
func (h *FallbackHandler) ExecuteWithFallback(
	ctx context.Context,
	models []config.ModelConfig,
	executor func(context.Context, config.ModelConfig) ([]byte, error),
) (*FallbackResult, []byte, error) {
	totalModels := len(models)
	var lastErr error
	if totalModels == 0 {
		return nil, nil, fmt.Errorf("no models configured")
	}

	for i, model := range models {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cb := h.getCircuitBreaker(model.ModelID)

		// Skip models with open circuit breakers
		if !cb.Wait(ctx) {
			h.logger.Info("circuit breaker open, skipping model",
				"model", model.ModelID,
				"attempt", i+1,
				"total", totalModels,
			)
			continue
		}

		h.logger.Info("attempting model",
			"model", model.ModelID,
			"attempt", i+1,
			"total", totalModels,
		)

		body, err := executor(ctx, model)
		if err == nil {
			cb.RecordSuccess()
			h.logger.Info("model succeeded",
				"model", model.ModelID,
				"attempt", i+1,
			)
			return &FallbackResult{
				ModelID:     model.ModelID,
				Success:     true,
				Attempted:   i + 1,
				TotalModels: totalModels,
			}, body, nil
		}

		lastErr = err
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			cb.RecordNeutral()
			return nil, nil, err
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
			cb.RecordNeutral()
		} else {
			cb.RecordFailure()
		}
		h.logger.Warn("model failed, trying fallback",
			"model", model.ModelID,
			"error", err,
			"remaining", totalModels-i-1,
			"circuit_state", cb.State(),
		)
	}

	return &FallbackResult{
		ModelID:     models[0].ModelID,
		Success:     false,
		Attempted:   totalModels,
		TotalModels: totalModels,
	}, nil, fmt.Errorf("all models failed (%d configured): %w", totalModels, lastError(lastErr))
}

// ObserveStreamingSuccess lets a live successful streaming request immediately
// restore a model circuit, including when concurrent non-streaming calls failed.
func (h *FallbackHandler) ObserveStreamingSuccess(modelID string) {
	h.getCircuitBreaker(modelID).RecordSuccess()
}

// GetFallbackChain returns the fallback chain for a given primary model.
func GetFallbackChain(primary config.ModelConfig, fallbacks map[string][]config.ModelConfig) []config.ModelConfig {
	chain := []config.ModelConfig{primary}

	if fb, exists := fallbacks[primary.ModelID]; exists {
		chain = append(chain, fb...)
	}

	return chain
}

// IsRetryableError determines if an error is worth retrying with a fallback.
func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	// Retry on network errors, timeouts, rate limits, server errors
	retryable := []string{
		"timeout",
		"connection refused",
		"connection reset",
		"rate limit",
		"429",
		"503",
		"502",
		"500",
	}

	for _, sub := range retryable {
		if strings.Contains(errStr, sub) {
			return true
		}
	}
	return false
}

// GetCircuitStates returns the state of all circuit breakers.
func (h *FallbackHandler) GetCircuitStates() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()

	states := make(map[string]string)
	for modelID, cb := range h.circuitBreakers {
		state := cb.State()
		switch state {
		case CircuitClosed:
			states[modelID] = "closed"
		case CircuitHalfOpen:
			states[modelID] = "half_open"
		case CircuitOpen:
			states[modelID] = "open"
		default:
			states[modelID] = "unknown"
		}
	}
	return states
}

func lastError(err error) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("upstream temporarily unavailable: circuit breaker open")
}
