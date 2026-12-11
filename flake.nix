{
  description = "testscript development harness";

  inputs.omnixiah.url = "tarball+https://git.tatikoma.dev/omnixiah/omnixiah/archive/master.tar.gz";

  outputs =
    { self, omnixiah }:
    let
      inherit (omnixiah.inputs.flake-utils.lib) eachDefaultSystem;
    in
    eachDefaultSystem (
      system:
      let
        pkgs = omnixiah.pkgs.${system};
      in
      {
        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go
            just
            tree-sitter
            nodejs
            stdenv.cc
          ];

          # never fetch a toolchain: the compiler must come from nixpkgs
          GOTOOLCHAIN = "local";
          GOTELEMETRY = "off";
        };
      }
    );
}
