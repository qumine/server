#!/bin/sh
set -eu
mkdir -p out
javac --release 8 -cp asm.jar -d out Agent.java Transform.java Hooks.java Voice.java
printf 'Premain-Class: io.qumine.probe.Agent\nBoot-Class-Path: hooks.jar\n' > agent.mf
cd out
jar cfm ../agent.jar ../agent.mf io/qumine/probe/Agent.class
jar cf ../hooks.jar io/qumine/probe/Hooks*.class io/qumine/probe/Voice*.class
jar cf ../transform.jar io/qumine/probe/Transform*.class
