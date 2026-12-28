"""Binary sensors: radio connectivity, system settings, per-room bypass and alarms."""

from __future__ import annotations

from homeassistant.components.binary_sensor import BinarySensorDeviceClass, BinarySensorEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant
from homeassistant.helpers.device_registry import DeviceInfo

from .const import DOMAIN
from .entity import UponorWsEntity, UponorWsRoomEntity, setup_room_platform


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry, async_add_entities) -> None:
    data = hass.data[DOMAIN][entry.entry_id]
    client = data["client"]
    async_add_entities(
        [
            UponorWsRadioSensor(entry, client),
            UponorWsSettingSensor(entry, client, "autobalance", "mdi:scale-balance"),
            UponorWsSettingSensor(entry, client, "supply_diagnostic", "mdi:thermometer-water"),
        ]
    )
    setup_room_platform(
        hass,
        entry,
        async_add_entities,
        lambda room_id: [
            UponorWsBypassSensor(entry, client, room_id, data["gateway_device_id"]),
            UponorWsRadioAlarmSensor(entry, client, room_id, data["gateway_device_id"]),
            UponorWsAlarmSensor(entry, client, room_id, data["gateway_device_id"], "battery_alarm"),
            UponorWsAlarmSensor(entry, client, room_id, data["gateway_device_id"], "technical_alarm"),
        ],
    )


class UponorWsRadioSensor(UponorWsEntity, BinarySensorEntity):
    """On when uhomed is reachable and hears radio traffic."""

    _attr_device_class = BinarySensorDeviceClass.CONNECTIVITY
    _attr_entity_category = EntityCategory.DIAGNOSTIC
    _attr_translation_key = "radio"

    def __init__(self, entry: ConfigEntry, client) -> None:
        super().__init__(entry, client)
        self._attr_unique_id = f"{DOMAIN}_radio"
        host, port = entry.data["host"], entry.data["port"]
        self._attr_device_info = DeviceInfo(identifiers={(DOMAIN, f"{host}:{port}")})

    @property
    def available(self) -> bool:
        return True  # this sensor itself reports the connection state

    @property
    def is_on(self) -> bool:
        return self._client.radio_ok

    @property
    def extra_state_attributes(self):
        s = self._client.status
        return {
            "websocket_connected": self._client.connected,
            "uhomed_version": s.get("version"),
            "last_frame": s.get("last_frame"),
            "frames": s.get("frames"),
            "records": s.get("records"),
            "rejected_data_frames": s.get("rejected_data_frames"),
        }


class UponorWsSettingSensor(UponorWsEntity, BinarySensorEntity):
    """A system setting on the I-167, on when it is active there."""

    _attr_entity_category = EntityCategory.DIAGNOSTIC

    def __init__(self, entry: ConfigEntry, client, key: str, icon: str) -> None:
        super().__init__(entry, client)
        self._key = key
        self._attr_translation_key = key
        self._attr_icon = icon
        self._attr_unique_id = f"{DOMAIN}_{key}"
        host, port = entry.data["host"], entry.data["port"]
        self._attr_device_info = DeviceInfo(identifiers={(DOMAIN, f"{host}:{port}")})

    @property
    def is_on(self) -> bool | None:
        return self._client.system.get(self._key)

    @property
    def available(self) -> bool:
        return self._client.connected and not self._client.radio_silent and self.is_on is not None


class UponorWsBypassSensor(UponorWsRoomEntity, BinarySensorEntity):
    """On when bypass is enabled for the room (set on the I-167)."""

    _attr_translation_key = "bypass"
    _unavailable_on_radio_alarm = False  # a setting, not a measurement

    def __init__(self, entry, client, room_id, gateway_device_id) -> None:
        super().__init__(entry, client, room_id, gateway_device_id)
        self._attr_unique_id = f"{DOMAIN}_{room_id}_bypass"

    @property
    def is_on(self) -> bool | None:
        return (self.room or {}).get("bypass")


class UponorWsRadioAlarmSensor(UponorWsRoomEntity, BinarySensorEntity):
    """On when the controller has lost contact with the room's thermostat.

    Raised by the system about an hour after the thermostat went silent
    (dead batteries, removed from the wall); the I-167 shows "Term. saknas".
    """

    _attr_device_class = BinarySensorDeviceClass.PROBLEM
    _attr_entity_category = EntityCategory.DIAGNOSTIC
    _attr_translation_key = "radio_alarm"
    _unavailable_on_radio_alarm = False  # this sensor reports the alarm

    def __init__(self, entry, client, room_id, gateway_device_id) -> None:
        super().__init__(entry, client, room_id, gateway_device_id)
        self._attr_unique_id = f"{DOMAIN}_{room_id}_radio_alarm"

    @property
    def is_on(self) -> bool | None:
        return (self.room or {}).get("radio_alarm")


class UponorWsAlarmSensor(UponorWsRoomEntity, BinarySensorEntity):
    """Battery or technical alarm for a room's thermostat.

    These do not make the room unavailable: its values still arrive.
    """

    _attr_entity_category = EntityCategory.DIAGNOSTIC
    _unavailable_on_radio_alarm = False

    def __init__(self, entry, client, room_id, gateway_device_id, key: str) -> None:
        super().__init__(entry, client, room_id, gateway_device_id)
        self._key = key
        self._attr_translation_key = key
        self._attr_unique_id = f"{DOMAIN}_{room_id}_{key}"
        # battery: on means low; problem: on means a problem
        self._attr_device_class = (
            BinarySensorDeviceClass.BATTERY if key == "battery_alarm" else BinarySensorDeviceClass.PROBLEM
        )

    @property
    def is_on(self) -> bool | None:
        return (self.room or {}).get(self._key)
