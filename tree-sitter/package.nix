# The testscript tree-sitter grammar as an independently consumable
# package. Built from the committed generated parser sources; Node.js and
# grammar regeneration are not required at build time.
{
  lib,
  stdenv,
  tree-sitter,
}:

let
  meta = builtins.fromJSON (builtins.readFile ./tree-sitter.json);
in
tree-sitter.buildGrammar {
  language = "testscript";
  version = meta.metadata.version;
  src = ./.;

  meta = with lib; {
    description = "Tree-sitter grammar for the testscript scripting language";
    homepage = meta.metadata.links.repository;
    license = licenses.mit;
    platforms = platforms.unix;
  };
}
