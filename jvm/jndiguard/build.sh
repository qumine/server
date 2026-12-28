#!/bin/sh
# Builds the Log4Shell guard agent. ASM stays in its own jars so it is loaded
# in a private class loader at run time, never on the game's class path.
set -eu
mkdir -p out
javac --release 8 -cp "asm.jar:asm-tree.jar" -d out Agent.java Guard.java SelfTest.java
printf 'Premain-Class: io.qumine.jndiguard.Agent\nCan-Retransform-Classes: true\n' > agent.mf
(cd out && jar cfm ../agent.jar ../agent.mf io/qumine/jndiguard/Agent.class \
  && jar cf ../guard.jar io/qumine/jndiguard/Guard*.class io/qumine/jndiguard/SelfTest*.class)
# Build gate: fail the image build if the guard's behavior regresses.
javac --release 8 -cp "asm.jar:asm-tree.jar:out" -d out GuardTest.java
java -cp "out:asm.jar:asm-tree.jar" io.qumine.jndiguard.GuardTest
