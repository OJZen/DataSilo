package com.ojun.collectorsetup;

import android.content.Context;
import android.content.SharedPreferences;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.Base64;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.security.KeyStore;
import java.util.Arrays;

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

final class GatewaySession {
    private static final String KEY_ALIAS = "collector-gateway-pairing";
    private static final String PAIRING = "pairing";
    private static final int IV_SIZE = 12;
    private final SharedPreferences preferences;

    GatewaySession(Context context) {
        preferences = context.getSharedPreferences("collector-gateway", Context.MODE_PRIVATE);
    }

    synchronized String read() throws Exception {
        String value = preferences.getString(PAIRING, null);
        if (value == null) return null;
        byte[] data = Base64.decode(value, Base64.NO_WRAP);
        if (data.length < IV_SIZE + 16) throw new IOException("连接记录损坏");
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.DECRYPT_MODE, getKey(), new GCMParameterSpec(128, data, 0, IV_SIZE));
        return new String(cipher.doFinal(data, IV_SIZE, data.length - IV_SIZE), StandardCharsets.UTF_8);
    }

    synchronized void save(String value) throws Exception {
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.ENCRYPT_MODE, getKey());
        byte[] iv = cipher.getIV();
        if (iv.length != IV_SIZE) throw new IOException("保存连接失败");
        byte[] encrypted = cipher.doFinal(value.getBytes(StandardCharsets.UTF_8));
        byte[] data = Arrays.copyOf(iv, iv.length + encrypted.length);
        System.arraycopy(encrypted, 0, data, iv.length, encrypted.length);
        if (!preferences.edit().putString(PAIRING, Base64.encodeToString(data, Base64.NO_WRAP)).commit()) {
            throw new IOException("保存连接失败");
        }
    }

    synchronized void replaceIfCurrent(String current, String verified) throws Exception {
        if (current.equals(read())) save(verified);
    }

    synchronized void clear() {
        preferences.edit().remove(PAIRING).apply();
    }

    private SecretKey getKey() throws Exception {
        KeyStore store = KeyStore.getInstance("AndroidKeyStore");
        store.load(null);
        SecretKey existing = (SecretKey) store.getKey(KEY_ALIAS, null);
        if (existing != null) return existing;
        KeyGenerator generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        generator.init(new KeyGenParameterSpec.Builder(KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256).build());
        return generator.generateKey();
    }
}
