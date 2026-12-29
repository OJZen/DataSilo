package com.ojun.collectorsetup;

import android.util.Base64;

import org.json.JSONObject;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.Proxy;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.security.cert.Certificate;
import java.security.cert.CertificateException;
import java.security.cert.CertificateFactory;
import java.security.cert.X509Certificate;
import java.util.List;

import javax.net.ssl.HttpsURLConnection;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.SSLPeerUnverifiedException;
import javax.net.ssl.SSLSocketFactory;
import javax.net.ssl.TrustManager;
import javax.net.ssl.X509TrustManager;

final class GatewayClient {
    private static final int RESPONSE_LIMIT = 2 * 1024 * 1024;
    private volatile URI origin;
    private final URI initialOrigin;
    private final String originalPairing;
    private final String token;
    private final byte[] pin;
    private final String pinText;
    private final SSLSocketFactory sockets;

    private GatewayClient(URI origin, String token, X509Certificate certificate, String pairing) throws Exception {
        this.origin = initialOrigin = origin;
        originalPairing = pairing;
        this.token = token;
        pin = publicKeyPin(certificate);
        StringBuilder hex = new StringBuilder(64);
        for (byte value : pin) {
            hex.append(Character.forDigit((value & 0xff) >>> 4, 16));
            hex.append(Character.forDigit(value & 15, 16));
        }
        pinText = hex.toString();
        X509TrustManager trustedGateway = new X509TrustManager() {
            @Override public void checkServerTrusted(X509Certificate[] chain, String authType) throws CertificateException {
                if (chain == null || chain.length == 0) throw new CertificateException("Missing gateway certificate");
                verifyGateway(chain[0]);
            }

            @Override public void checkClientTrusted(X509Certificate[] chain, String authType) throws CertificateException {
                throw new CertificateException("Client certificate authentication is unavailable");
            }

            @Override public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[0]; }
        };
        SSLContext tls = SSLContext.getInstance("TLS");
        tls.init(null, new TrustManager[]{trustedGateway}, null);
        sockets = tls.getSocketFactory();
    }

    private static byte[] publicKeyPin(X509Certificate certificate) throws CertificateException {
        try {
            return MessageDigest.getInstance("SHA-256").digest(certificate.getPublicKey().getEncoded());
        } catch (NoSuchAlgorithmException error) {
            throw new CertificateException(error);
        }
    }

    private void verifyGateway(X509Certificate certificate) throws CertificateException {
        certificate.checkValidity();
        if (!MessageDigest.isEqual(pin, publicKeyPin(certificate))) throw new CertificateException("Gateway public key mismatch");
    }

    static GatewayClient fromPairing(String payload) throws Exception {
        if (payload == null || payload.length() > 4096) throw new IOException("连接码格式无效");
        JSONObject data = new JSONObject(payload);
        if (data.optInt("v") != 1 || !"collector-gateway".equals(data.optString("type"))) {
            throw new IOException("请扫描网关网页生成的连接二维码");
        }
        URI parsed = new URI(data.getString("url"));
        if (!"https".equals(parsed.getScheme()) || parsed.getHost() == null ||
                parsed.getPort() < 1 || parsed.getPort() > 65535 || parsed.getRawUserInfo() != null ||
                parsed.getRawQuery() != null || parsed.getRawFragment() != null ||
                !(parsed.getPath().isEmpty() || "/".equals(parsed.getPath()))) {
            throw new IOException("网关 HTTPS 地址无效");
        }
        String token = data.getString("token");
        if (!token.matches("[A-Za-z0-9_-]{24,128}")) throw new IOException("只读令牌格式无效");
        byte[] encoded = Base64.decode(data.getString("certificate"), Base64.DEFAULT);
        X509Certificate certificate = (X509Certificate) CertificateFactory.getInstance("X.509")
                .generateCertificate(new ByteArrayInputStream(encoded));
        URI origin = new URI("https", null, parsed.getHost(), parsed.getPort(), null, null, null);
        return new GatewayClient(origin, token, certificate, payload);
    }

    String address() { return origin.toASCIIString(); }
    String tokenPrefix() { return token.substring(0, 11); }

    String pairingCode() throws Exception {
        URI current = origin;
        return current.equals(initialOrigin) ? originalPairing :
                new JSONObject(originalPairing).put("url", current.toASCIIString()).toString();
    }

    JSONObject overview() throws Exception {
        URI previous = origin;
        try {
            return request(previous, "/overview", 3500, 4500, null);
        } catch (GatewayResponse error) {
            throw error;
        } catch (IOException original) {
            List<URI> hints;
            try {
                hints = GatewayDiscovery.find(pinText);
            } catch (IOException ignored) {
                throw original;
            }
            for (URI hint : hints) {
                if (hint.equals(previous)) continue;
                try {
                    JSONObject data = request(hint, "/overview", 1500, 2200, null);
                    origin = hint;
                    return data;
                } catch (GatewayResponse error) {
                    throw error;
                } catch (IOException ignored) {
                    // Each hint must prove its identity over TLS before it can become the saved address.
                }
            }
            throw original;
        }
    }

    JSONObject get(String path) throws Exception {
        return request(origin, path, 3500, 4500, null);
    }

    JSONObject enroll(JSONObject form) throws Exception {
        return request(origin, "/enrollment", 3500, 15000, form);
    }

    private JSONObject request(URI address, String path, int connectTimeout, int readTimeout, JSONObject form) throws Exception {
        HttpsURLConnection connection = (HttpsURLConnection) new URI(address + "/api/v1" + path)
                .toURL().openConnection(Proxy.NO_PROXY);
        connection.setSSLSocketFactory(sockets);
        connection.setHostnameVerifier((host, session) -> {
            try {
                Certificate[] chain = session.getPeerCertificates();
                if (chain.length == 0 || !(chain[0] instanceof X509Certificate)) return false;
                verifyGateway((X509Certificate) chain[0]);
                return true;
            } catch (CertificateException | SSLPeerUnverifiedException ignored) {
                return false;
            }
        });
        connection.setInstanceFollowRedirects(false);
        connection.setConnectTimeout(connectTimeout);
        connection.setReadTimeout(readTimeout);
        connection.setUseCaches(false);
        connection.setRequestProperty("Accept", "application/json");
        connection.setRequestProperty("Authorization", "Bearer " + token);
        try {
            if (form != null) {
                byte[] data = form.toString().getBytes(StandardCharsets.UTF_8);
                connection.setRequestMethod("POST");
                connection.setRequestProperty("Content-Type", "application/json");
                connection.setFixedLengthStreamingMode(data.length);
                connection.setDoOutput(true);
                try (OutputStream output = connection.getOutputStream()) { output.write(data); }
            }
            int status = connection.getResponseCode();
            if (status == 401 || form == null && status == 403) throw new GatewayResponse("网关访问已失效，请重新连接");
            if (status == 200 || form != null && status == 201) return readJson(connection.getInputStream());
            if (form != null && status == 404) throw new GatewayResponse("请先升级网关，再在手机上绑定采集器");
            String issue = "网关返回 HTTP " + status;
            if (form != null && connection.getErrorStream() != null) {
                try { issue = readJson(connection.getErrorStream()).optString("error", issue); }
                catch (Exception ignored) { /* Keep the HTTP status as a fallback. */ }
            }
            throw new GatewayResponse(issue);
        } catch (SSLHandshakeException error) {
            throw new IOException("网关证书验证失败，正在等待已配对的网关恢复连接", error);
        } finally {
            connection.disconnect();
        }
    }

    private static JSONObject readJson(InputStream stream) throws Exception {
        try (InputStream input = stream) {
            ByteArrayOutputStream data = new ByteArrayOutputStream();
            byte[] buffer = new byte[4096];
            for (int n; (n = input.read(buffer)) != -1; ) {
                if (data.size() + n > RESPONSE_LIMIT) throw new IOException("网关响应过大");
                data.write(buffer, 0, n);
            }
            return new JSONObject(new String(data.toByteArray(), StandardCharsets.UTF_8));
        }
    }

    static final class GatewayResponse extends IOException {
        GatewayResponse(String message) { super(message); }
    }
}
