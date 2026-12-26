package signing

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
)

// ArtifactFormat identifies the inspected binary, archive, or installer format
// from magic bytes/headers rather than filename extensions alone.
type ArtifactFormat string

const (
	FormatUnknown      ArtifactFormat = "unknown"
	FormatMachO        ArtifactFormat = "macho"
	FormatPEExecutable ArtifactFormat = "pe-exe"
	FormatPEDLL        ArtifactFormat = "pe-dll"
	FormatMSI          ArtifactFormat = "msi"
	FormatMSIX         ArtifactFormat = "msix"
	FormatPkg          ArtifactFormat = "pkg"
	FormatDMG          ArtifactFormat = "dmg"
	FormatELF          ArtifactFormat = "elf"
	FormatTarGz        ArtifactFormat = "tar.gz"
	FormatZip          ArtifactFormat = "zip"
)

// ArtifactInspection describes the binary/package format discovered from file contents.
type ArtifactInspection struct {
	Path      string
	Format    ArtifactFormat
	OSHint    string
	ArchHint  string
	SizeBytes int64
}

var (
	machoMagic32BE = []byte{0xfe, 0xed, 0xfa, 0xce}
	machoMagic32LE = []byte{0xce, 0xfa, 0xed, 0xfe}
	machoMagic64BE = []byte{0xfe, 0xed, 0xfa, 0xcf}
	machoMagic64LE = []byte{0xcf, 0xfa, 0xed, 0xfe}
	machoFatBE     = []byte{0xca, 0xfe, 0xba, 0xbe}
	machoFatLE     = []byte{0xbe, 0xba, 0xfe, 0xca}
	ole2Header     = []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}
	xarMagic       = []byte{'x', 'a', 'r', '!'}
	elfMagic       = []byte{0x7f, 'E', 'L', 'F'}
	gzipMagic      = []byte{0x1f, 0x8b}
	zipMagic       = []byte{'P', 'K', 0x03, 0x04}
	zipEmptyMagic  = []byte{'P', 'K', 0x05, 0x06}
	udifTrailer    = []byte{'k', 'o', 'l', 'y'}
)

// InspectArtifactFile validates that path is a regular non-symlink file and
// classifies its format via header/trailer magic bytes.
func InspectArtifactFile(path string) (ArtifactInspection, error) {
	r, closeInput, err := openPathRegular(path, maxArchiveEntry)
	if err != nil {
		return ArtifactInspection{}, err
	}
	defer closeInput()
	data, err := r.readAll()
	if err != nil {
		return ArtifactInspection{}, err
	}

	return InspectArtifactBytes(path, data)
}

// InspectArtifactBytes classifies artifact bytes using magic headers/trailers.
func InspectArtifactBytes(path string, data []byte) (ArtifactInspection, error) {
	out := ArtifactInspection{
		Path:      path,
		Format:    FormatUnknown,
		SizeBytes: int64(len(data)),
	}
	if len(data) < 4 {
		return out, fmt.Errorf("artifact %s too small (%d bytes) to classify", path, len(data))
	}

	head4 := data[:4]
	switch {
	case isMachOHeader(head4):
		out.Format = FormatMachO
		out.OSHint = "darwin"
		out.ArchHint = detectMachOArch(data)
		return out, nil
	case bytes.HasPrefix(data, elfMagic):
		out.Format = FormatELF
		out.OSHint = "linux"
		out.ArchHint = detectELFArch(data)
		return out, nil
	case bytes.HasPrefix(data, xarMagic):
		out.Format = FormatPkg
		out.OSHint = "darwin"
		return out, nil
	case len(data) >= len(ole2Header) && bytes.HasPrefix(data, ole2Header):
		if strings.EqualFold(filepath.Ext(path), ".msi") {
			out.Format = FormatMSI
			out.OSHint = "windows"
			return out, nil
		}
		return out, fmt.Errorf("OLE2 compound file %s does not identify as .msi installer", path)
	case isPE(data):
		if isPEDLL(data) {
			out.Format = FormatPEDLL
		} else {
			out.Format = FormatPEExecutable
		}
		out.OSHint = "windows"
		out.ArchHint = detectPEArch(data)
		return out, nil
	case len(data) >= 512 && bytes.Equal(data[len(data)-512:len(data)-508], udifTrailer):
		out.Format = FormatDMG
		out.OSHint = "darwin"
		return out, nil
	case bytes.HasPrefix(data, gzipMagic):
		out.Format = FormatTarGz
		return out, nil
	case bytes.HasPrefix(data, zipMagic) || bytes.HasPrefix(data, zipEmptyMagic):
		if isMSIXZip(data) {
			out.Format = FormatMSIX
			out.OSHint = "windows"
			return out, nil
		}
		out.Format = FormatZip
		return out, nil
	default:
		return out, fmt.Errorf("unsupported or unrecognized artifact format in %s", path)
	}
}

func isMachOHeader(head []byte) bool {
	if len(head) < 4 {
		return false
	}
	return bytes.Equal(head, machoMagic32BE) ||
		bytes.Equal(head, machoMagic32LE) ||
		bytes.Equal(head, machoMagic64BE) ||
		bytes.Equal(head, machoMagic64LE) ||
		bytes.Equal(head, machoFatBE) ||
		bytes.Equal(head, machoFatLE)
}

func detectMachOArch(data []byte) string {
	if len(data) < 8 {
		return ""
	}
	head := data[:4]
	if bytes.Equal(head, machoFatBE) || bytes.Equal(head, machoFatLE) {
		return "universal"
	}
	var cpuType uint32
	if bytes.Equal(head, machoMagic32LE) || bytes.Equal(head, machoMagic64LE) {
		cpuType = binary.LittleEndian.Uint32(data[4:8])
	} else {
		cpuType = binary.BigEndian.Uint32(data[4:8])
	}
	switch cpuType {
	case 0x0100000c:
		return "arm64"
	case 0x01000007:
		return "amd64"
	default:
		return ""
	}
}

func peHeaderOffset(data []byte) (int, bool) {
	if len(data) < 0x40 || data[0] != 'M' || data[1] != 'Z' {
		return 0, false
	}
	off := int(binary.LittleEndian.Uint32(data[0x3c:0x40]))
	if off < 0 || off+24 > len(data) {
		return 0, false
	}
	if !bytes.Equal(data[off:off+4], []byte{'P', 'E', 0x00, 0x00}) {
		return 0, false
	}
	return off, true
}

func isPE(data []byte) bool {
	_, ok := peHeaderOffset(data)
	return ok
}

func isPEDLL(data []byte) bool {
	off, ok := peHeaderOffset(data)
	if !ok {
		return false
	}
	characteristics := binary.LittleEndian.Uint16(data[off+22 : off+24])
	return characteristics&0x2000 != 0
}

func detectPEArch(data []byte) string {
	off, ok := peHeaderOffset(data)
	if !ok {
		return ""
	}
	machine := binary.LittleEndian.Uint16(data[off+4 : off+6])
	switch machine {
	case 0x8664:
		return "amd64"
	case 0xaa64:
		return "arm64"
	case 0x014c:
		return "386"
	default:
		return ""
	}
}

func detectELFArch(data []byte) string {
	if len(data) < 20 {
		return ""
	}
	var machine uint16
	switch data[5] {
	case 1:
		machine = binary.LittleEndian.Uint16(data[18:20])
	case 2:
		machine = binary.BigEndian.Uint16(data[18:20])
	default:
		return ""
	}
	switch machine {
	case 0x003e:
		return "amd64"
	case 0x00b7:
		return "arm64"
	case 0x0003:
		return "386"
	default:
		return ""
	}
}

func isMSIXZip(data []byte) bool {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	for _, f := range zr.File {
		if strings.EqualFold(filepath.Base(f.Name), "AppxManifest.xml") {
			return true
		}
	}
	return false
}
