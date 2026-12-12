{
  description = "testscript development harness";

  inputs.omnixiah.url = "tarball+https://git.tatikoma.dev/omnixiah/omnixiah/archive/master.tar.gz";

  outputs =
    {
      self,
      omnixiah,
    }:
    let
      inherit (omnixiah.inputs.flake-utils.lib) eachDefaultSystem;
    in
    eachDefaultSystem (
      system:
      let
        pkgs = omnixiah.pkgs.${system};
      in
      rec {
        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go
            just
            tree-sitter
            nodejs
            stdenv.cc
            ast-grep
          ];

          # never fetch a toolchain: the compiler must come from nixpkgs
          GOTOOLCHAIN = "local";
          GOTELEMETRY = "off";
        };

        packages.tree-sitter-testscript = pkgs.callPackage ./tree-sitter/package.nix {
          inherit (pkgs) tree-sitter;
        };
        packages.default = packages.tree-sitter-testscript;

        # nix flake check must validate more than compilation: the corpus
        # tests and the committed generated sources are checked too.
        checks =
          let
            grammar = packages.tree-sitter-testscript;
          in
          {
            tree-sitter-testscript = grammar;

            # Corpus tests: the CLI parses the committed corpus against
            # the grammar directory in place. XDG_CACHE_HOME redirects
            # the CLI's parser build cache out of the (read-only) HOME.
            tree-sitter-corpus =
              pkgs.runCommand "tree-sitter-testscript-corpus"
                {
                  nativeBuildInputs = [
                    pkgs.tree-sitter
                    pkgs.nodejs
                    pkgs.stdenv.cc
                  ];
                  env.XDG_CACHE_HOME = "/tmp/cache";
                }
                ''
                  cp -r ${./tree-sitter} src
                  chmod -R u+w src
                  cd src
                  tree-sitter test
                  touch $out
                '';

            # Generated-source drift: regeneration must not change the
            # committed parser sources.
            tree-sitter-generated =
              pkgs.runCommand "tree-sitter-testscript-generated"
                {
                  nativeBuildInputs = [
                    pkgs.tree-sitter
                    pkgs.nodejs
                    pkgs.stdenv.cc
                  ];
                  env.XDG_CACHE_HOME = "/tmp/cache";
                }
                ''
                  cp -r ${./tree-sitter} src
                  chmod -R u+w src
                  cd src
                  tree-sitter generate
                  rm -f grammar.js
                  diff -r --exclude=grammar.js . ${./tree-sitter}
                  touch $out
                '';
          };
      }
    );
}
