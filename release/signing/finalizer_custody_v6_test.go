package signing

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// Exercise the shared finalizer with records that claim the expected raw
// identity, without invoking any native signer or using external artifacts.
func TestFinalizeCustodyBindsUnsignedBytesAndPlatformOwner(t *testing.T) {
	raw := make([]byte, 64)
	copy(raw, "\x7fELF")
	raw[4], raw[5] = 2, 1
	binary.LittleEndian.PutUint16(raw[18:20], 62)
	substitute := append([]byte(nil), raw...)
	substitute[len(substitute)-1] = 1
	digest := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	spec := TargetSpec{
		ID: "tool", TargetOS: "linux", TargetArch: "amd64",
		RawRelPath: "tool", RawFormat: FormatELF, AssetRelPath: "tool",
		Signer: SignerNone, PreSignSHA256: digest(raw),
	}
	for _, mode := range []PolicyMode{ModeDisabled, ModeRequired} {
		t.Run(string(mode), func(t *testing.T) {
			for _, tc := range []struct {
				name, owner string
				data        []byte
				wantErr     bool
			}{
				{"exact", "linux", raw, false},
				{"substituted-unsigned-final", "linux", substitute, true},
				{"wrong-platform-directory", "windows", raw, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					base := t.TempDir()
					platformDirs := map[string]string{"linux": filepath.Join(base, "linux"), "windows": filepath.Join(base, "windows")}
					out := platformDirs[tc.owner]
					if err := os.Mkdir(out, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(out, spec.AssetRelPath), tc.data, 0600); err != nil {
						t.Fatal(err)
					}
					record := SignedAssetRecord{
						ID: spec.ID, TargetOS: spec.TargetOS, TargetArch: spec.TargetArch, AssetRelPath: spec.AssetRelPath,
						RawSHA256: spec.PreSignSHA256, FinalSHA256: digest(tc.data),
					}
					receipt, err := FinalizeReleaseChecksums(SigningRequest{PolicyMode: mode, Targets: []TargetSpec{spec}}, platformDirs, []SignedAssetRecord{record})
					if tc.wantErr {
						if err == nil || receipt != nil {
							t.Fatal("finalizer accepted mismatched file custody")
						}
						return
					}
					if err != nil || receipt == nil || len(receipt.Assets) != 1 || receipt.Assets[0].FinalSHA256 != spec.PreSignSHA256 {
						t.Fatalf("matching raw asset refused: %v", err)
					}
				})
			}
		})
	}
}
