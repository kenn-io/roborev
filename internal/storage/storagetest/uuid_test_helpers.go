package storagetest

import (
	"crypto/sha256"
	"uuid"
)

func TestUUID(label string) uuid.UUID {
	sum := sha256.Sum256([]byte(label))
	var id uuid.UUID
	copy(id[:], sum[:len(id)])
	return id
}

func TestUUIDPtr(label string) *uuid.UUID {
	return new(TestUUID(label))
}
