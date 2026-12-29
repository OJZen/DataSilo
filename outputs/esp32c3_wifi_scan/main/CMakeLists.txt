idf_component_register(SRCS "main.c" "pms5003t.c"
                       PRIV_REQUIRES esp_driver_gpio esp_driver_uart esp_event esp_netif esp_wifi nvs_flash)
