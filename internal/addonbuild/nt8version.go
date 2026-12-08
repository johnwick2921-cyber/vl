package addonbuild

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// ── the NinjaTrader program version (fix/addon-builder-nt8-819-1125, final review P3-1) ──
//
// NinjaTrader auto-updates itself (8.1.9.0 on 2026-11-15, 8.1.9.1 on 2026-11-28), and
// an AddOn proven under one NinjaTrader program is not proven under another. The
// version is the FileVersion of NinjaTrader.Core.dll in the NinjaTrader bin folder the
// build uses (nt8BinWindows), read straight from the file through its /mnt/<drive>
// path: no Windows program runs.

// nt8CoreDll is the NinjaTrader program file whose version is "the NinjaTrader version".
const nt8CoreDll = "NinjaTrader.Core.dll"

// NT8BinWSL is the WSL path of the NinjaTrader bin folder the build uses
// (nt8BinWindows(exe) read from Linux): the folder of exe when exe is written with
// forward slashes (a D:/... path becomes /mnt/d/...), else the standard install
// location /mnt/c/Program Files/NinjaTrader 8/bin.
func NT8BinWSL(exe string) string {
	if exe != "" {
		dir := filepath.Dir(exe)
		if dir != "." && dir != "" {
			if len(dir) >= 2 && dir[1] == ':' && isASCIILetter(dir[0]) {
				return "/mnt/" + strings.ToLower(dir[:1]) + filepath.ToSlash(dir[2:])
			}
			return dir
		}
	}
	return "/mnt/c/Program Files/NinjaTrader 8/bin"
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// NT8Version reads the FileVersion of NinjaTrader.Core.dll in NT8BinWSL(exe), as
// "major.minor.build.revision" (e.g. "8.1.9.1"). Any failed read is an error, never a
// guess.
func NT8Version(exe string) (string, error) {
	p := filepath.Join(NT8BinWSL(exe), nt8CoreDll)
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("the NinjaTrader version: %w", err)
	}
	v, err := FileVersionFromPE(b)
	if err != nil {
		return "", fmt.Errorf("the NinjaTrader version: %s: %w", p, err)
	}
	return v, nil
}

// vsFixedFileInfoSig is VS_FIXEDFILEINFO.dwSignature.
const vsFixedFileInfoSig = 0xFEEF04BD

// FileVersionFromPE returns the file version of a PE file's VS_VERSIONINFO resource:
// the fixed file info (VS_FIXEDFILEINFO) that follows the "VS_VERSION_INFO" key. b
// must parse as a PE file and hold exactly one such key with a valid fixed file info.
func FileVersionFromPE(b []byte) (string, error) {
	f, err := pe.NewFile(bytes.NewReader(b))
	if err != nil {
		return "", fmt.Errorf("not a PE file: %w", err)
	}
	_ = f.Close()
	key := utf16LEBytes("VS_VERSION_INFO\x00")
	found := ""
	for off := 0; ; {
		i := bytes.Index(b[off:], key)
		if i < 0 {
			break
		}
		k := off + i
		off = k + 2
		// VS_VERSIONINFO: wLength, wValueLength, wType (6 bytes), the 32-byte key, 2
		// bytes of padding to a 32-bit boundary, then VS_FIXEDFILEINFO.
		fixed := k + len(key) + 2
		if k < 6 || fixed+16 > len(b) {
			continue
		}
		if binary.LittleEndian.Uint16(b[k-4:]) < 52 { // wValueLength: sizeof(VS_FIXEDFILEINFO)
			continue
		}
		if binary.LittleEndian.Uint32(b[fixed:]) != vsFixedFileInfoSig {
			continue
		}
		ms, ls := binary.LittleEndian.Uint32(b[fixed+8:]), binary.LittleEndian.Uint32(b[fixed+12:])
		v := fmt.Sprintf("%d.%d.%d.%d", ms>>16, ms&0xffff, ls>>16, ls&0xffff)
		if found != "" && found != v {
			return "", fmt.Errorf("two version resources disagree (%s and %s)", found, v)
		}
		found = v
	}
	if found == "" {
		return "", errors.New("no VS_VERSION_INFO resource with a fixed file version")
	}
	return found, nil
}

func utf16LEBytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(out[2*i:], c)
	}
	return out
}
