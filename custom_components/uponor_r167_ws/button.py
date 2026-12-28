"""Set the I-167's clock from Home Assistant."""

from __future__ import annotations

from datetime import timedelta

from homeassistant.components.button import ButtonEntity
from homeassistant.config_entries import ConfigEntry
from homeassistant.const import EntityCategory
from homeassistant.core import HomeAssistant
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.util import dt as dt_util

from .client import UponorWsError
from .const import DOMAIN
from .entity import UponorWsEntity

# The I-167 changes to and from summer time by itself. Keep away from that
# moment so the two do not change the clock on top of each other.
DST_MARGIN = timedelta(hours=3)


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry, async_add_entities) -> None:
    client = hass.data[DOMAIN][entry.entry_id]["client"]
    async_add_entities([UponorWsSyncClockButton(entry, client)])


def near_dst_change() -> bool:
    """Whether summer time starts or ends within DST_MARGIN of now."""
    now = dt_util.utcnow()
    return (
        dt_util.as_local(now - DST_MARGIN).utcoffset()
        != dt_util.as_local(now + DST_MARGIN).utcoffset()
    )


class UponorWsSyncClockButton(UponorWsEntity, ButtonEntity):
    """Sets the I-167's date and time.

    Only available when the I-167 runs the modified firmware: Uponor's own
    ignores the clock.
    """

    _attr_translation_key = "sync_clock"
    _attr_icon = "mdi:clock-check-outline"
    _attr_entity_category = EntityCategory.CONFIG

    def __init__(self, entry: ConfigEntry, client) -> None:
        super().__init__(entry, client)
        self._attr_unique_id = f"{DOMAIN}_sync_clock"
        host, port = entry.data["host"], entry.data["port"]
        self._attr_device_info = DeviceInfo(identifiers={(DOMAIN, f"{host}:{port}")})

    @property
    def available(self) -> bool:
        return (
            self._client.connected
            and not self._client.radio_silent
            and bool(self._client.system.get("clock_settable"))
        )

    async def async_press(self) -> None:
        if near_dst_change():
            raise HomeAssistantError(
                "Summer time starts or ends within a few hours. Try again later."
            )
        try:
            await self._client.set_clock()
        except UponorWsError as err:
            raise HomeAssistantError(f"Could not set the clock: {err}") from err
