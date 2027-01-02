fn main() {
    cc::Build::new()
        .file("vendor/linenoise/linenoise.c")
        .include("vendor/linenoise")
        .flag("-Wall")
        .flag("-O2")
        .compile("linenoise");

    let mut acp = cc::Build::new();
    acp.include("../c").define("_GNU_SOURCE", None);
    for source in ["acp", "json", "store", "util"] {
        println!("cargo:rerun-if-changed=../c/{source}.c");
        println!("cargo:rerun-if-changed=../c/{source}.h");
        acp.file(format!("../c/{source}.c"));
    }
    acp.compile("acp");
    println!("cargo:rerun-if-changed=vendor/linenoise/linenoise.c");
    println!("cargo:rerun-if-changed=vendor/linenoise/linenoise.h");
}
