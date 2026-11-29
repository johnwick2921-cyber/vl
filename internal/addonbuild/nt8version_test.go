package addonbuild

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ── final review P3-1: the NinjaTrader program version (NinjaTrader.Core.dll FileVersion) ──

// versionResource is a VS_VERSIONINFO block holding only its VS_FIXEDFILEINFO with file
// version a.b.c.d (the layout Windows writes: 6-byte header, the UTF-16 key, 2 bytes of
// padding, the 52-byte fixed info). Its PRODUCT version is a.(b+1).c.(d+1), so a reader
// that took the product version would read another number.
func versionResource(a, b, c, d uint16) []byte {
	var buf bytes.Buffer
	key := utf16LEBytes("VS_VERSION_INFO\x00")
	total := 6 + len(key) + 2 + 52
	_ = binary.Write(&buf, binary.LittleEndian, []uint16{uint16(total), 52, 0})
	buf.Write(key)
	buf.Write([]byte{0, 0})
	_ = binary.Write(&buf, binary.LittleEndian, []uint32{
		vsFixedFileInfoSig, 0x00010000,
		uint32(a)<<16 | uint32(b), uint32(c)<<16 | uint32(d), // file version
		uint32(a)<<16 | uint32(b+1), uint32(c)<<16 | uint32(d+1), // product version (differs on purpose)
		0x3f, 0, 0x40004, 2, 0, 0, 0,
	})
	return buf.Bytes()
}

// peWith is a minimal valid PE32 image whose one section holds body.
func peWith(body []byte) []byte {
	const lfanew, rawOffset, rva = 0x40, 0x200, 0x2000
	raw := (len(body) + 0x1ff) &^ 0x1ff
	var b bytes.Buffer
	dos := make([]byte, lfanew)
	dos[0], dos[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(dos[0x3c:], lfanew)
	b.Write(dos)
	b.WriteString("PE\x00\x00")
	_ = binary.Write(&b, binary.LittleEndian, pe.FileHeader{Machine: pe.IMAGE_FILE_MACHINE_I386, NumberOfSections: 1,
		SizeOfOptionalHeader: uint16(binary.Size(pe.OptionalHeader32{})), Characteristics: 0x2102})
	_ = binary.Write(&b, binary.LittleEndian, pe.OptionalHeader32{Magic: 0x10b, SectionAlignment: 0x2000, FileAlignment: 0x200,
		ImageBase: 0x10000000, SizeOfImage: 0x4000, SizeOfHeaders: rawOffset, Subsystem: 3, NumberOfRvaAndSizes: 16})
	_ = binary.Write(&b, binary.LittleEndian, pe.SectionHeader32{Name: [8]uint8{'.', 'r', 's', 'r', 'c'},
		VirtualSize: uint32(len(body)), VirtualAddress: rva, SizeOfRawData: uint32(raw), PointerToRawData: rawOffset, Characteristics: 0x40000040})
	b.Write(make([]byte, rawOffset-b.Len()))
	b.Write(body)
	b.Write(make([]byte, raw-len(body)))
	return b.Bytes()
}

func TestFileVersionFromPEReadsTheFixedFileVersion(t *testing.T) {
	img := peWith(append(append([]byte("some resource bytes before"), versionResource(8, 1, 9, 1)...), []byte("after")...))
	v, err := FileVersionFromPE(img)
	if err != nil || v != "8.1.9.1" {
		t.Fatalf("FileVersionFromPE = %q, %v; want 8.1.9.1", v, err)
	}
	for _, c := range []struct {
		name string
		b    []byte
	}{
		{"not a PE file", append([]byte("MZ but nothing else "), versionResource(8, 1, 9, 1)...)},
		{"a PE file with no version resource", peWith([]byte("no version here"))},
		{"a key with no fixed file info after it", peWith(append(utf16LEBytes("VS_VERSION_INFO\x00"), make([]byte, 64)...))},
		{"two version resources that disagree", peWith(append(versionResource(8, 1, 9, 0), versionResource(8, 1, 9, 1)...))},
	} {
		if v, err := FileVersionFromPE(c.b); err == nil {
			t.Errorf("%s: read version %q, want an error (never a guess)", c.name, v)
		}
	}
}

// NT8BinWSL is the folder nt8BinWindows names, seen from Linux: the version is read from
// the SAME NinjaTrader install the build compiles against.
func TestNT8BinWSLIsTheFolderTheBuildUses(t *testing.T) {
	for _, c := range []struct{ exe, want string }{
		{"", "/mnt/c/Program Files/NinjaTrader 8/bin"},
		{`C:\Program Files\NinjaTrader 8\bin\NinjaTrader.exe`, "/mnt/c/Program Files/NinjaTrader 8/bin"}, // backslashes: the default, as the build
		{`D:\NT\bin\NinjaTrader.exe`, "/mnt/c/Program Files/NinjaTrader 8/bin"},
		{"/mnt/d/Apps/NT8/bin/NinjaTrader.exe", "/mnt/d/Apps/NT8/bin"},
		{"D:/Apps/NT8/bin/NinjaTrader.exe", "/mnt/d/Apps/NT8/bin"},
	} {
		if got := NT8BinWSL(c.exe); got != c.want {
			t.Errorf("NT8BinWSL(%q) = %q, want %q", c.exe, got, c.want)
		}
		if got, want := wslToWindows(NT8BinWSL(c.exe)), nt8BinWindows(c.exe); !strings.EqualFold(got, want) {
			t.Errorf("exe %q: the version is read from %q, the build uses %q", c.exe, got, want)
		}
	}
}

func TestNT8VersionReadsNinjaTraderCoreFromTheBinFolder(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "NT8", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.ToSlash(filepath.Join(bin, "NinjaTrader.exe"))
	if v, err := NT8Version(exe); err == nil {
		t.Fatalf("no NinjaTrader.Core.dll: read %q, want an error", v)
	}
	if err := os.WriteFile(filepath.Join(bin, "NinjaTrader.Core.dll"), peWith(versionResource(8, 1, 9, 0)), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, err := NT8Version(exe); err != nil || v != "8.1.9.0" {
		t.Fatalf("NT8Version = %q, %v; want 8.1.9.0", v, err)
	}
}
