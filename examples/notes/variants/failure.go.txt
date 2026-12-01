package main
import "testing"
func TestIntentionalFailure(t *testing.T) { t.Fatal("fixture build failure") }
