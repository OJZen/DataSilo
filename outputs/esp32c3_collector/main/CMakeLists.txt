idf_component_register(
    SRCS "main.c" "network.c" "wifi_profiles.c" "sample_log.c" "pms5003t.c"
         "event_log.c" "gateway_console.c" "network_time.c" "lan_identity.c" "lan_server.c"
         "epaper_demo.c" "epaper_ui.c" "epaper_view.c" "third_party/qrcodegen/qrcodegen.c"
    PRIV_REQUIRES esp_app_format esp_driver_gpio esp_driver_spi esp_driver_uart esp_event esp_https_server esp_netif esp_partition
                  esp_timer esp_wifi lwip mbedtls nvs_flash protocomm
)
