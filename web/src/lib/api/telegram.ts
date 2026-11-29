import type { TelegramConfig, TradeAlertSettings } from '../../types'
import { API_BASE, httpClient } from './helpers'

export const telegramApi = {
  async getTelegramConfig(): Promise<TelegramConfig> {
    const result = await httpClient.get<TelegramConfig>(`${API_BASE}/telegram`)
    if (!result.success) throw new Error('Failed to fetch Telegram config')
    return result.data!
  },

  async updateTelegramConfig(token: string, modelId?: string): Promise<void> {
    const result = await httpClient.post(`${API_BASE}/telegram`, {
      bot_token: token,
      model_id: modelId ?? '',
    })
    if (!result.success) throw new Error('Failed to save Telegram config')
  },

  async unbindTelegram(): Promise<void> {
    const result = await httpClient.delete(`${API_BASE}/telegram/binding`)
    if (!result.success) throw new Error('Failed to unbind Telegram')
  },

  async updateTelegramModel(modelId: string): Promise<void> {
    const result = await httpClient.post(`${API_BASE}/telegram/model`, {
      model_id: modelId,
    })
    if (!result.success) throw new Error('Failed to update Telegram model')
  },

  // Trade alerts (2026-11-28): the per-trader switch for the Telegram message
  // sent when a position opens / is added to / partly closes / closes.
  async getTradeAlerts(): Promise<TradeAlertSettings> {
    const result = await httpClient.get<TradeAlertSettings>(
      `${API_BASE}/telegram/trade-alerts`
    )
    if (!result.success) throw new Error('Failed to fetch trade alert switches')
    return result.data!
  },

  async setTradeAlert(traderId: string, enabled: boolean): Promise<void> {
    const result = await httpClient.post(`${API_BASE}/telegram/trade-alerts`, {
      trader_id: traderId,
      enabled,
    })
    if (!result.success) throw new Error('Failed to save trade alert switch')
  },
}
