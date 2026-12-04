package api

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnvelopeCode(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{`{"errno":-9}`, -9},
		{`{"error_code":31034}`, 31034},
		{`{}`, 0},
		{`{"errno":0,"error_code":5}`, 0},
	} {
		var e Envelope
		require.NoError(t, json.Unmarshal([]byte(tc.in), &e))
		assert.Equal(t, tc.want, e.Code(), "input %s", tc.in)
	}
}

func TestErrorMessage(t *testing.T) {
	assert.Contains(t, (&Error{Errno: 31034}).Error(), "too soon")
	assert.Contains(t, (&Error{Errno: 31034}).Error(), "31034")
	assert.Contains(t, (&Error{Errno: 987654}).Error(), "987654")
	assert.Contains(t, (&Error{Status: 500}).Error(), "500")
	assert.False(t, errors.Is(&Error{Errno: 104}, ErrBadCookie))
}

func TestClassification(t *testing.T) {
	for _, c := range []int{31034, 31080, 36001, 36012, 36031, 9001} {
		assert.True(t, IsRetryable(c), "%d", c)
	}
	for _, c := range []int{0, -6, -8, -9, 2, 58, 104, 450016} {
		assert.False(t, IsRetryable(c), "%d", c)
	}
	assert.True(t, IsRateLimit(31034))
	assert.False(t, IsRateLimit(31080))
	assert.True(t, IsStaleToken(4000023))
	assert.True(t, IsStaleToken(450016))
	assert.False(t, IsStaleToken(-6))
}
