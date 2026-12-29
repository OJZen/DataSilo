package com.ojun.collectorsetup;

import java.io.IOException;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.Inet4Address;
import java.net.InetAddress;
import java.net.InterfaceAddress;
import java.net.NetworkInterface;
import java.net.SocketTimeoutException;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Enumeration;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Set;
import java.util.UUID;
import java.util.concurrent.TimeUnit;

final class GatewayDiscovery {
    private static final int PORT = 45128;
    private static final int MAX_HINTS = 4;
    private static final long WAIT_MS = 1200;

    static List<URI> find(String pin) throws IOException {
        String nonce = UUID.randomUUID().toString().replace("-", "");
        byte[] query = ("COLLECTOR_GATEWAY_DISCOVER 1 " + pin + " " + nonce).getBytes(StandardCharsets.US_ASCII);
        Set<URI> results = new LinkedHashSet<>();
        try (DatagramSocket socket = new DatagramSocket()) {
            socket.setBroadcast(true);
            boolean sent = false;
            for (InetAddress address : broadcasts()) {
                try {
                    socket.send(new DatagramPacket(query, query.length, address, PORT));
                    sent = true;
                } catch (IOException ignored) {
                    // Some interfaces cannot send broadcasts. Keep trying the others.
                }
            }
            if (!sent) return Collections.emptyList();
            long end = System.nanoTime() + TimeUnit.MILLISECONDS.toNanos(WAIT_MS);
            byte[] buffer = new byte[192];
            while (results.size() < MAX_HINTS) {
                long remaining = end - System.nanoTime();
                if (remaining <= 0) break;
                socket.setSoTimeout((int) Math.max(1, TimeUnit.NANOSECONDS.toMillis(remaining)));
                DatagramPacket packet = new DatagramPacket(buffer, buffer.length);
                try {
                    socket.receive(packet);
                } catch (SocketTimeoutException ignored) {
                    break;
                }
                InetAddress peer = packet.getAddress();
                if (packet.getPort() != PORT || packet.getLength() == buffer.length || !isLocal(peer)) continue;
                String[] fields = new String(buffer, 0, packet.getLength(), StandardCharsets.US_ASCII).split(" ");
                if (fields.length != 5 || !"COLLECTOR_GATEWAY".equals(fields[0]) || !"1".equals(fields[1]) ||
                        !pin.equals(fields[2]) || !nonce.equals(fields[3]) || !fields[4].matches("[0-9]{1,5}")) continue;
                int port = Integer.parseInt(fields[4]);
                if (port > 0 && port <= 65535) results.add(URI.create("https://" + peer.getHostAddress() + ":" + port));
            }
        }
        return new ArrayList<>(results);
    }

    private static Set<InetAddress> broadcasts() throws IOException {
        Set<InetAddress> result = new LinkedHashSet<>();
        result.add(InetAddress.getByName("255.255.255.255"));
        Enumeration<NetworkInterface> interfaces = NetworkInterface.getNetworkInterfaces();
        while (interfaces != null && interfaces.hasMoreElements()) {
            NetworkInterface iface = interfaces.nextElement();
            if (!iface.isUp() || iface.isLoopback()) continue;
            for (InterfaceAddress address : iface.getInterfaceAddresses()) {
                if (isLocal(address.getAddress()) && address.getBroadcast() != null) result.add(address.getBroadcast());
            }
        }
        return result;
    }

    private static boolean isLocal(InetAddress address) {
        return address instanceof Inet4Address &&
                (address.isSiteLocalAddress() || address.isLinkLocalAddress() || address.isLoopbackAddress());
    }
}
