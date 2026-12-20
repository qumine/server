#!/bin/sh
# From the repository root, with a JDK and the pinned ASM jar.
set -eu
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cp jvm/probe/*.java jvm/probe/build.sh test/voice/*.java "$dir/"
cp "${ASM_JAR:?Set ASM_JAR to the pinned ASM dependency}" "$dir/asm.jar"
cd "$dir"
sh build.sh
javac --release 8 -d fixture Voicechat.java Server.java
java -javaagent:agent.jar=voice -cp fixture de.maxhenkel.voicechat.Voicechat 3>ids
grep -q '00000000-0000-0000-0000-000000000001' ids
grep -q '00000000-0000-0000-0000-000000000003' ids
if grep -q '00000000-0000-0000-0000-000000000002' ids; then exit 1; fi
tail -1 ids | grep -q '^voice $'
