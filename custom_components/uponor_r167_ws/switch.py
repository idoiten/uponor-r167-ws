"""ECO mode and other settings for the whole system, and bypass per room."""

from __future__ import annotations

from homeassistant.components.switch import SwitchEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers.device_registry import DeviceInfo

from .client import UponorWsError
from .const import DOMAIN
from .entity import UponorWsEntity, UponorWsRoomEntity, setup_room_platform


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry, async_add_entities) -> None:
    data = hass.data[DOMAIN][entry.entry_id]
    client = data["client"]
    async_add_entities(
        [
            UponorWsEcoModeSwitch(entry, client),
            UponorWsSettingSwitch(entry, client, "autobalance", "mdi:scale-balance"),
            UponorWsSettingSwitch(entry, client, "supply_diagnostic", "mdi:thermometer-water"),
        ]
    )
    setup_room_platform(
        hass,
        entry,
        async_add_entities,
        lambda room_id: [UponorWsBypassSwitch(entry, client, room_id, data["gateway_device_id"])],
    )


class UponorWsEcoModeSwitch(UponorWsEntity, SwitchEntity):
    """On when the system is set to Away (ECO) on the I-167.

    Every room whose thermostat switch is on Comfort/ECO then lowers its
    setpoint by its ECO offset. Switching waits until the I-167 reports
    the new state.
    """

    _attr_translation_key = "eco_mode"
    _attr_icon = "mdi:leaf"

    def __init__(self, entry: ConfigEntry, client) -> None:
        super().__init__(entry, client)
        self._attr_unique_id = f"{DOMAIN}_eco_mode"
        host, port = entry.data["host"], entry.data["port"]
        self._attr_device_info = DeviceInfo(identifiers={(DOMAIN, f"{host}:{port}")})

    @property
    def is_on(self) -> bool | None:
        return self._client.system.get("eco_mode")

    @property
    def available(self) -> bool:
        return self._client.connected and not self._client.radio_silent and self.is_on is not None

    async def async_turn_on(self, **kwargs) -> None:
        await self._set(True)

    async def async_turn_off(self, **kwargs) -> None:
        await self._set(False)

    async def _set(self, on: bool) -> None:
        try:
            await self._client.set_eco_mode(on)
        except UponorWsError as err:
            raise HomeAssistantError(f"Could not change ECO mode: {err}") from err


class UponorWsSettingSwitch(UponorWsEntity, SwitchEntity):
    """A system setting on the I-167.

    Switching waits until the I-167 reports the new state.
    """

    _attr_entity_category = EntityCategory.CONFIG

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

    async def async_turn_on(self, **kwargs) -> None:
        await self._set(True)

    async def async_turn_off(self, **kwargs) -> None:
        await self._set(False)

    async def _set(self, on: bool) -> None:
        try:
            await self._client.set_system_setting(self._key, on)
        except UponorWsError as err:
            raise HomeAssistantError(f"Could not change the setting: {err}") from err


class UponorWsBypassSwitch(UponorWsRoomEntity, SwitchEntity):
    """Bypass for a room: its loops open when no other room's are open.

    That way the heat source always has flow.

    uhomed refuses a third room, as the I-167 does.
    """

    _attr_translation_key = "bypass"
    _attr_entity_category = EntityCategory.CONFIG
    _unavailable_on_radio_alarm = False  # a setting, not a measurement

    def __init__(self, entry, client, room_id, gateway_device_id) -> None:
        super().__init__(entry, client, room_id, gateway_device_id)
        self._attr_unique_id = f"{DOMAIN}_{room_id}_bypass"

    @property
    def is_on(self) -> bool | None:
        return (self.room or {}).get("bypass")

    async def async_turn_on(self, **kwargs) -> None:
        await self._set(True)

    async def async_turn_off(self, **kwargs) -> None:
        await self._set(False)

    async def _set(self, on: bool) -> None:
        try:
            await self._client.set_bypass(self._room_id, on)
        except UponorWsError as err:
            raise HomeAssistantError(f"Could not change bypass: {err}") from err
