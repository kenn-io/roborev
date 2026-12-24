package daemontest

import (
	"crypto/sha256"
	"uuid"
)

func UUID(label string) uuid.UUID {
	sum := sha256.Sum256([]byte(label))
	var id uuid.UUID
	copy(id[:], sum[:len(id)])
	return id
}

func UUIDPtr(label string) *uuid.UUID {
	return new(UUID(label))
}
