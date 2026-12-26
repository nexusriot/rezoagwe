'use strict';

/**
 * Electron's safeStorage as the settings use it, or null where there is no
 * secret storage worth the name: with no keyring running, Linux falls back to a
 * password that is the same in every copy of Chromium.
 */
function systemSecrets(safeStorage, platform = process.platform) {
  try {
    if (!safeStorage || !safeStorage.isEncryptionAvailable()) return null;
    if (platform === 'linux' && ['basic_text', 'unknown'].includes(safeStorage.getSelectedStorageBackend())) return null;
  } catch {
    return null;
  }
  return {
    encrypt: (text) => safeStorage.encryptString(text).toString('base64'),
    decrypt: (sealed) => safeStorage.decryptString(Buffer.from(sealed, 'base64')),
  };
}

module.exports = { systemSecrets };
