{
  description = "testscript development harness";

  inputs = {
    omnixiah.url = "tarball+https://git.tatikoma.dev/omnixiah/omnixiah/archive/master.tar.gz";
    overlay.url = "tarball+https://git.tatikoma.dev/infra/overlay/archive/master.tar.gz";
    overlay.inputs.omnixiah.follows = "omnixiah";
  };

  outputs =
    inputs@{
      self,
      omnixiah,
      overlay,
    }:
    let
      inherit (omnixiah.inputs) flake-utils treefmt-nix;
      inherit (omnixiah.lib)
        composeManyExtensions
        ;
      inherit (flake-utils.lib) eachDefaultSystem;
      inherit (builtins)
        attrNames
        concatMap
        concatStringsSep
        fromJSON
        isList
        readFile
        ;

      # Every locked flake input as a store path, so tools in the shell
      # can reach inputs without network access.
      flakeInputs =
        let
          lock = fromJSON (readFile ./flake.lock);
          walk =
            node: inputs:
            concatMap (
              name:
              let
                edge = lock.nodes.${node}.inputs.${name};
                input = inputs.${name};
              in
              if isList edge then
                [ ]
              else
                [ "${input.sourceInfo.outPath or input.outPath}" ] ++ walk edge (input.inputs or { })
            ) (attrNames (lock.nodes.${node}.inputs or { }));
        in
        walk lock.root inputs;
    in
    eachDefaultSystem (
      system:
      let
        pkgs = omnixiah.pkgs.${system}.extend (composeManyExtensions [
          overlay.overlays.default
          (
            final: prev:
            let
              inherit (prev)
                fetchurl
                ;
            in
            {
              gotools = prev.gotools.overrideAttrs (oldAttrs: {
                patches = (oldAttrs.patches or [ ]) ++ [
                  (fetchurl {
                    # https://github.com/golang/go/issues/64271
                    # required for ci to properly check imports fmt
                    url = "https://patch-diff.githubusercontent.com/raw/golang/tools/pull/554.patch";
                    hash = "sha256-I3pQSDi1JYRZ55SDtNXoA3u6Aqd3qrx+PBeLPe4EGQE=";
                  })
                ];
              });
            }
          )
        ]);

        treefmtEval = treefmt-nix.lib.evalModule pkgs {
          projectRootFile = "flake.nix";

          programs.deadnix.enable = true;
          programs.deadnix.priority = 1;
          programs.deadnix.no-lambda-arg = true;

          programs.statix.enable = true;
          programs.statix.priority = 2;

          programs.nixfmt.enable = true;
          programs.nixfmt.priority = 3;

          programs.golines.enable = true;
          programs.gofumpt.enable = true;
          programs.goimports.enable = true;

          settings.formatter.golines.priority = 4;
          settings.formatter.gofumpt.priority = 5;
          settings.formatter.goimports.priority = 6;
          settings.formatter.golines.options = [
            "-m"
            "120"
          ];
          settings.formatter.goimports.options = [
            "-regroup"
            "-format-only"
            "-local"
            "git.tatikoma.dev/corpix/testscript"
          ];
        };

        fmt-check = pkgs.runCommand "fmt-check" { } ''
          cp -r ${self} src
          chmod -R u+w src
          cd src
          ${treefmtEval.config.build.wrapper}/bin/treefmt --ci
          touch $out
        '';
      in
      rec {
        devShells.default = pkgs.mkShell {
          packages =
            with pkgs;
            [
              go
              just
              tree-sitter
              nodejs
              stdenv.cc
              ast-grep

              gofumpt
              gotools
              betteralign
              golines
            ]
            ++ [ treefmtEval.config.build.wrapper ];

          FLAKE_INPUTS = concatStringsSep " " flakeInputs;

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
            inherit fmt-check;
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

        formatter = treefmtEval.config.build.wrapper;
      }
    );
}
