package hub

import (
	"testing"
	"time"

	"github.com/zzjcool/anotify/cmd/anode/internal/clock"
	"github.com/zzjcool/anotify/internal/protocol"
)

func TestHeartbeatSlotsComeFromInjectedClock(t *testing.T) {
	const dummyURL = "ws://127.0.0.1:1"
	client, err := New(dummyURL, "node-secret", testNode(t, dummyURL, ""))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(24 * time.Hour)
	fake := clock.NewFake(start)
	client.Clock = fake

	client.noteAwaitAck(&protocol.LeaseRenewFrame{Type: protocol.FrameLeaseRenew, TaskID: "t", Attempt: 1, LeaseID: "l"})
	if got := client.awaitRenew.Load(); got != start.UnixNano() {
		t.Fatalf("等待回执的时刻必须来自注入时钟：%d，期望 %d", got, start.UnixNano())
	}

	fake.Advance(time.Second)
	client.noteInbound(&protocol.ConfigChangedFrame{Type: protocol.FrameConfigChanged})
	if got := client.lastFrame.Load(); got != fake.Now().UnixNano() {
		t.Fatalf("最后收帧时刻必须来自注入时钟：%d，期望 %d", got, fake.Now().UnixNano())
	}
	if got := client.awaitRenew.Load(); got != start.UnixNano() {
		t.Fatalf("非配对帧不得清掉等待槽：%d", got)
	}

	client.noteInbound(&protocol.LeaseAckFrame{Type: protocol.FrameLeaseAck, TaskID: "t", Attempt: 1, LeaseID: "l"})
	if got := client.awaitRenew.Load(); got != 0 {
		t.Fatalf("配对的 lease.ack 必须清零等待槽：%d", got)
	}
}
