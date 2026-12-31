package transport

// #897：媒体下载结果 ownership 构造函数与零拷贝分配回归测试。

import (
	"bytes"
	"context"
	"io"
	"runtime"
	"testing"
)

// TestNewOwnedMediaDownloadResultTransfersOwnershipAndMatchesDefensive897 验证
// owned 构造函数不复制字节、与防御性构造函数元数据一致，并保留 nil/空值语义。
func TestNewOwnedMediaDownloadResultTransfersOwnershipAndMatchesDefensive897(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\nowned-media-result-897")
	ownedInput := bytes.Clone(png)
	owned := NewOwnedMediaDownloadResult(ownedInput, "", "photo.png")
	defensiveInput := bytes.Clone(png)
	defensive := NewMediaDownloadResult(defensiveInput, "", "photo.png")

	if owned.Hash != defensive.Hash || owned.Size != defensive.Size ||
		owned.MIME != defensive.MIME || owned.Filename != defensive.Filename {
		t.Fatalf("owned result = %+v, defensive = %+v", owned, defensive)
	}
	if owned.Hash != mediaFixtureHashForTest(png) || owned.Size != int64(len(png)) ||
		owned.MIME != "image/png" || owned.Filename != "photo.png" {
		t.Fatalf("owned metadata = %+v", owned)
	}
	if len(owned.Data) != len(ownedInput) || &owned.Data[0] != &ownedInput[0] {
		t.Fatal("NewOwnedMediaDownloadResult copied input bytes instead of taking ownership")
	}
	rc, err := owned.Reader(context.Background())
	if err != nil {
		t.Fatalf("owned Reader: %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, png) {
		t.Fatalf("owned Reader = %q, %v / %v", got, readErr, closeErr)
	}

	// 调用方在转移所有权后修改原缓冲会体现在结果上（证明未复制）；
	// 防御性构造函数仍保持隔离。
	ownedInput[0] ^= 0xff
	if owned.Data[0] != ownedInput[0] {
		t.Fatal("owned result does not alias transferred buffer")
	}
	defensiveInput[0] ^= 0xff
	if !bytes.Equal(defensive.Data, png) {
		t.Fatal("NewMediaDownloadResult did not clone input bytes")
	}

	emptyOwned := NewOwnedMediaDownloadResult(nil, "", "")
	if emptyOwned.Data == nil || len(emptyOwned.Data) != 0 || emptyOwned.Size != 0 || emptyOwned.MIME != "" {
		t.Fatalf("NewOwnedMediaDownloadResult(nil) = %+v, want non-nil empty data", emptyOwned)
	}
	if emptyOwned.Hash != mediaFixtureHashForTest(nil) {
		t.Fatalf("empty owned hash = %q, want sha256(empty)", emptyOwned.Hash)
	}
	zeroOwned := NewOwnedMediaDownloadResult([]byte{}, "", "")
	if zeroOwned.Data == nil || len(zeroOwned.Data) != 0 || zeroOwned.Hash != emptyOwned.Hash {
		t.Fatalf("NewOwnedMediaDownloadResult(empty) = %+v", zeroOwned)
	}

	explicitMIME := NewOwnedMediaDownloadResult(bytes.Clone(png), "application/custom", "x.bin")
	if explicitMIME.MIME != "application/custom" || explicitMIME.Filename != "x.bin" {
		t.Fatalf("explicit metadata = %+v", explicitMIME)
	}

	repeatedA := NewOwnedMediaDownloadResult(bytes.Clone(png), "", "photo.png")
	repeatedB := NewOwnedMediaDownloadResult(bytes.Clone(png), "", "photo.png")
	if repeatedA.Hash != owned.Hash || repeatedB.Hash != owned.Hash ||
		repeatedA.Size != repeatedB.Size || repeatedA.MIME != repeatedB.MIME {
		t.Fatalf("repeated owned constructors are not deterministic: %+v / %+v", repeatedA, repeatedB)
	}
}

func measureMediaAllocBytes897(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestNewOwnedMediaDownloadResultAvoidsDuplicateAllocation897 用 8 MiB 负载测量
// TotalAlloc：owned 构造函数不得复制负载，防御性构造函数仍必须分配副本。
func TestNewOwnedMediaDownloadResultAvoidsDuplicateAllocation897(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, 8<<20)
	var owned MediaDownloadResult
	ownedAlloc := measureMediaAllocBytes897(func() {
		owned = NewOwnedMediaDownloadResult(payload, "application/octet-stream", "a.bin")
	})
	runtime.KeepAlive(owned)

	var defensive MediaDownloadResult
	defensiveAlloc := measureMediaAllocBytes897(func() {
		defensive = NewMediaDownloadResult(payload, "application/octet-stream", "a.bin")
	})
	runtime.KeepAlive(defensive)

	if owned.Hash != defensive.Hash || owned.Size != defensive.Size || !bytes.Equal(owned.Data, defensive.Data) {
		t.Fatalf("owned/defensive results differ: %d/%d vs %d/%d", owned.Size, len(owned.Data), defensive.Size, len(defensive.Data))
	}
	if limit := uint64(len(payload)) / 2; ownedAlloc >= limit {
		t.Fatalf("owned constructor allocated %d bytes for %d-byte payload, want < %d (duplicate copy)", ownedAlloc, len(payload), limit)
	}
	if defensiveAlloc < uint64(len(payload)) {
		t.Fatalf("defensive constructor allocated %d bytes for %d-byte payload, want >= payload copy", defensiveAlloc, len(payload))
	}
}
