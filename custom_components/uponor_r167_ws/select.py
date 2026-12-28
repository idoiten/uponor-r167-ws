"""Comfort setting per room."""

from __future__ import annotations

from homeassistant.components.select import SelectEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import HomeAssistantError

from .client import UponorWsError
from .const import DOMAIN
from .entity import UponorWsRoomEntity, setup_room_platform

OFF = "off"


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry, async_add_entities) -> None:
    data = hass.data[DOMAIN][entry.entry_id]
    setup_room_platform(
        hass,
        entry,
        async_add_entities,
        lambda room_id: [
            UponorWsComfortSetting(entry, data["client"], room_id, data["gateway_device_id"])
        ],
    )


class UponorWsComfortSetting(UponorWsRoomEntity, SelectEntity):
    """Keeps some heat in the floor while the room itself needs none."""

    _attr_translation_key = "comfort_setting"
    _attr_icon = "mdi:heat-wave"
    _attr_entity_category = EntityCategory.CONFIG
    _attr_options = [OFF, *(str(p) for p in range(5, 13))]
    _unavailable_on_radio_alarm = False  # a setting, not a measurement

    def __init__(self, entry, client, room_id, gateway_device_id) -> None:
        super().__init__(entry, client, room_id, gateway_device_id)
        self._attr_unique_id = f"{DOMAIN}_{room_id}_comfort_setting"

    @property
    def available(self) -> bool:
        # missing when uhomed is older than 0.16.0
        return super().available and self.room.get("comfort_setting") is not None

    @property
    def current_option(self) -> str | None:
        percent = (self.room or {}).get("comfort_setting")
        if percent is None:
            return None
        option = str(percent) if percent else OFF
        return option if option in self._attr_options else None

    async def async_select_option(self, option: str) -> None:
        try:
            await self._client.set_comfort_setting(self._room_id, 0 if option == OFF else int(option))
        except UponorWsError as err:
            raise HomeAssistantError(f"Could not change the comfort setting: {err}") from err
