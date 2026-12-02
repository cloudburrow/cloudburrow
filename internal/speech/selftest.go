package speech

import (
	"context"
	"fmt"

	"github.com/tetratelabs/wazero"
)

// SelfTest runs code in each of the package's WebAssembly modules (rnnoise,
// opencore-amr and whisper.cpp) through wazero's compiler, without a model
// and without the network. wazero writes its machine code to anonymous
// memory it then makes executable, which a macOS binary signed with the
// hardened runtime may run only with the
// com.apple.security.cs.allow-unsigned-executable-memory entitlement;
// without it the kernel kills the process on the first call into a module
// (v0.10.0's Speech transcription). The release signs the darwin
// binaries with packaging/macos/cloudburrow.entitlements and runs this
// (`cloudburrow selftest wasm`) on the signed binary, so a signature that
// cannot run them is never published.
func SelfTest(ctx context.Context) error {
	// One frame of silence through the denoiser.
	if _, err := Denoise(ctx, make([]float32, rnnoiseFrame)); err != nil {
		return err
	}
	// One AMR "no data" frame (type 15) through the decoder.
	if _, _, err := amrPCM([]byte("#!AMR\n\x7c"), false, 1); err != nil {
		return err
	}
	// whisper.cpp's initialisation and an allocation, which need no model.
	if err := start(); err != nil {
		return err
	}
	mod, err := rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize"))
	if err != nil {
		return fmt.Errorf("starting whisper.cpp: %v", err)
	}
	defer mod.Close(context.Background())
	malloc, free := mod.ExportedFunction("cb_malloc"), mod.ExportedFunction("cb_free")
	if malloc == nil || free == nil {
		return fmt.Errorf("whisper.wasm does not export cb_malloc and cb_free")
	}
	p, err := malloc.Call(ctx, 64)
	if err != nil || len(p) == 0 || p[0] == 0 {
		return fmt.Errorf("whisper.cpp's cb_malloc: %v", err)
	}
	if _, err := free.Call(ctx, p[0]); err != nil {
		return fmt.Errorf("whisper.cpp's cb_free: %v", err)
	}
	return nil
}
