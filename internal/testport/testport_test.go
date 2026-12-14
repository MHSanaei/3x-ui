package testport

import "testing"

func TestReserveSkipsAPortTheProcessStillHolds(t *testing.T) {
	kernel := []int{41001, 41001, 41002}
	probe := func() (int, error) {
		port := kernel[0]
		kernel = kernel[1:]
		return port, nil
	}
	first, second := reserve(t, probe), reserve(t, probe)
	if first != 41001 || second != 41002 {
		t.Fatalf("reserved %d then %d, want 41001 then 41002: a port the kernel repeats must not be handed out twice", first, second)
	}
}

func TestReserveFreesAPortWhenItsTestEnds(t *testing.T) {
	probe := func() (int, error) { return 41003, nil }
	for _, name := range []string{"first holder", "next holder"} {
		t.Run(name, func(t *testing.T) {
			if got := reserve(t, probe); got != 41003 {
				t.Fatalf("reserved %d, want 41003", got)
			}
		})
	}
}
