package de.maxhenkel.voicechat;

import java.util.UUID;
import de.maxhenkel.voicechat.voice.server.Server;

// Compatibility fixture. Two clients negotiate different versions on
// the same newer server. No game or voice keys are involved.
public final class Voicechat {
    public static final Voicechat SERVER = new Voicechat();
    public int getCompatibilityVersion(UUID player) {
        return Server.legacy.equals(player) ? 20 : 21;
    }
    public static void main(String[] args) throws Exception {
        Server server = new Server();
        Thread.sleep(600);
        server.close();
        Thread.sleep(300);
    }
}
