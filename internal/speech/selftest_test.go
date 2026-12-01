package speech

import (
	"context"
	"testing"
)

func TestSelfTest(t *testing.T) {
	if err := SelfTest(context.Background()); err != nil {
		t.Fatal(err)
	}
}
