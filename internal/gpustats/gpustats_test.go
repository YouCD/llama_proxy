package gpustats

import (
	"context"
	"errors"
	"testing"
)

func TestQueryParse(t *testing.T) {
	run := func(context.Context) ([]byte, error) {
		return []byte("0, NVIDIA H100 80GB HBM3, 73, 61440, 81520, 55, 62, 350.50\n" +
			"1, NVIDIA H100 80GB HBM3, 0, 1024, 81520, [N/A], 35, 71.20\n" +
			"2, NVIDIA GeForce RTX 2080 Ti, 81, 19568, 22528, 40.00, 57.47, 213.80\n"), nil
	}
	snap := query(context.Background(), run)
	if !snap.Available {
		t.Fatalf("expected available snapshot, got error: %s", snap.Error)
	}
	if len(snap.Gpus) != 3 {
		t.Fatalf("expected 2 gpus, got %d", len(snap.Gpus))
	}
	g0 := snap.Gpus[0]
	if g0.Index != 0 || g0.Name != "NVIDIA H100 80GB HBM3" || g0.Util != 73 ||
		g0.MemUsed != 61440 || g0.MemTotal != 81520 || g0.Fan != 55 || g0.Temp != 62 || g0.Power != 350.5 {
		t.Errorf("gpu0 parse mismatch: %+v", g0)
	}
	g1 := snap.Gpus[1]
	// [N/A] 风扇转速解析为 0
	if g1.Fan != 0 || g1.Power != 71.2 {
		t.Errorf("gpu1 parse mismatch: %+v", g1)
	}
	// 浮点上报的温度/风扇（如 "57.47"）应四舍五入取整，不能静默归 0
	g2 := snap.Gpus[2]
	if g2.Temp != 57 || g2.Fan != 40 || g2.Util != 81 {
		t.Errorf("gpu2 float parse mismatch: %+v", g2)
	}
}

// errNoSMI 是模拟 nvidia-smi 缺失的静态错误（err113）。
var errNoSMI = errors.New("nvidia-smi not found")

func TestQueryNoSMI(t *testing.T) {
	run := func(context.Context) ([]byte, error) { return nil, errNoSMI }
	snap := query(context.Background(), run)
	if snap.Available {
		t.Fatal("expected unavailable snapshot")
	}
	if snap.Gpus == nil {
		t.Fatal("expected non-nil gpus slice (JSON 应输出 [] 而非 null)")
	}
	if snap.Error == "" {
		t.Fatal("expected error message")
	}
}

func TestSignatureChange(t *testing.T) {
	a := &Snapshot{Available: true, Gpus: []GPU{{Index: 0, Util: 10, MemUsed: 100}}}
	b := &Snapshot{Available: true, Gpus: []GPU{{Index: 0, Util: 10, MemUsed: 100}}}
	c := &Snapshot{Available: true, Gpus: []GPU{{Index: 0, Util: 11, MemUsed: 100}}}
	if a.Signature() != b.Signature() {
		t.Fatal("same data must have same signature")
	}
	if a.Signature() == c.Signature() {
		t.Fatal("util change must change signature")
	}
}
