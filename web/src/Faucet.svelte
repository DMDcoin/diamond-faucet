<script>
  import { onMount } from 'svelte';
  import { toast, setDefaults as setToast } from 'bulma-toast';

  const ETH_ADDRESS_RE = /^(0x)?[0-9a-fA-F]{40}$/;

  let input = $state('');
  let faucetInfo = $state({
    account: '0x0000000000000000000000000000000000000000',
    network: 'DMD Diamond V4 Network',
    payout: '0.001',
    symbol: 'DMD',
    cooldown_minutes: 1440,
    explorer_url: '',
    testnet: false,
    ens_enabled: false,
    turnstile_sitekey: '',
  });
  let isLoading = $state(false);
  let infoLoaded = $state(false);
  let turnstileLoaded = $state(false);
  let widgetID = $state(null);
  let lastTx = $state(null);
  let captchaEl;
  let pendingTurnstile = null;
  let executedSinceReset = false;

  const callbackName = `turnstileOnLoad_${Date.now()}`;
  const captchaEnabled = $derived(Boolean(faucetInfo.turnstile_sitekey));
  const inputPlaceholder = $derived(
    faucetInfo.ens_enabled
      ? 'Enter your address or ENS name'
      : `Enter your ${faucetInfo.symbol || 'wallet'} address (0x...)`,
  );

  setToast({
    position: 'bottom-center',
    dismissible: true,
    pauseOnHover: true,
    closeOnClick: false,
    animate: { in: 'fadeIn', out: 'fadeOut' },
  });

  $effect(() => {
    const prefix = faucetInfo.testnet ? '[Testnet] ' : '';
    document.title = `${prefix}${faucetInfo.symbol} ${formatNetworkName(faucetInfo.network)} Faucet`;
  });

  $effect(() => {
    if (
      !captchaEnabled ||
      !turnstileLoaded ||
      widgetID !== null ||
      !captchaEl ||
      !window.turnstile
    ) {
      return;
    }
    try {
      widgetID = window.turnstile.render(captchaEl, {
        sitekey: faucetInfo.turnstile_sitekey,
        action: 'claim',
        execution: 'execute',
        appearance: 'interaction-only',
        callback: (token) => {
          if (pendingTurnstile) {
            const { resolve } = pendingTurnstile;
            pendingTurnstile = null;
            resolve(token);
          }
        },
        'error-callback': () => {
          if (pendingTurnstile) {
            const { reject } = pendingTurnstile;
            pendingTurnstile = null;
            reject(new Error('Turnstile challenge failed'));
          }
          return true;
        },
        'timeout-callback': () => {
          if (pendingTurnstile) {
            const { reject } = pendingTurnstile;
            pendingTurnstile = null;
            reject(new Error('Turnstile challenge timed out'));
          }
        },
        'expired-callback': () => {
          if (window.turnstile && widgetID !== null) {
            window.turnstile.reset(widgetID);
            executedSinceReset = false;
          }
        },
      });
    } catch (error) {
      console.error('Failed to render Cloudflare Turnstile:', error);
    }
  });

  onMount(() => {
    if (window.turnstile) {
      turnstileLoaded = true;
    }
    window[callbackName] = () => {
      turnstileLoaded = true;
    };

    fetch('/api/info')
      .then((res) => {
        if (!res.ok) throw new Error('Failed to fetch faucet info');
        return res.json();
      })
      .then((info) => {
        faucetInfo = { ...faucetInfo, ...info };
        infoLoaded = true;
      })
      .catch(() => {
        toast({
          message:
            'Failed to load faucet information. Please refresh the page.',
          type: 'is-danger',
        });
      });

    return () => {
      if (pendingTurnstile) {
        pendingTurnstile.reject(new Error('Component unmounted'));
        pendingTurnstile = null;
      }
      if (widgetID !== null && window.turnstile) {
        try {
          window.turnstile.remove(widgetID);
        } catch {
          // Ignore cleanup errors.
        }
      }
      delete window[callbackName];
    };
  });

  function requestTurnstileToken() {
    return new Promise((resolve, reject) => {
      const existing = window.turnstile.getResponse(widgetID);
      if (existing && !window.turnstile.isExpired(widgetID)) {
        resolve(existing);
        return;
      }
      pendingTurnstile = { resolve, reject };
      try {
        executedSinceReset = true;
        window.turnstile.execute(widgetID);
      } catch (err) {
        pendingTurnstile = null;
        reject(err);
      }
    });
  }

  async function handleRequest(e) {
    e.preventDefault();
    if (isLoading || !infoLoaded) return;

    let address = input.trim();
    if (!address) {
      toast({
        message: faucetInfo.ens_enabled
          ? 'Please enter an address or ENS name'
          : 'Please enter a wallet address',
        type: 'is-warning',
      });
      return;
    }

    isLoading = true;
    try {
      if (faucetInfo.ens_enabled && address.endsWith('.eth')) {
        const res = await fetch(`https://api.ensdata.net/${address}`, {
          headers: { Accept: 'application/json' },
        });
        if (!res.ok) throw new Error(`ENS lookup failed (${res.status})`);
        const data = await res.json();
        if (!data?.address || !ETH_ADDRESS_RE.test(data.address)) {
          toast({
            message: 'Invalid ENS name or no address found',
            type: 'is-warning',
          });
          return;
        }
        address = data.address;
      } else if (!ETH_ADDRESS_RE.test(address)) {
        toast({ message: 'Invalid wallet address', type: 'is-warning' });
        return;
      } else if (!address.startsWith('0x')) {
        address = '0x' + address;
      }

      const headers = { 'Content-Type': 'application/json' };
      if (captchaEnabled) {
        if (!turnstileLoaded || widgetID === null || !window.turnstile) {
          toast({
            message:
              'Security verification is still loading. Please try again in a moment.',
            type: 'is-warning',
          });
          return;
        }
        try {
          const token = await requestTurnstileToken();
          headers['cf-turnstile-response'] = token;
        } catch {
          toast({
            message: 'Verification failed. Please try again.',
            type: 'is-warning',
          });
          return;
        }
      }

      const res = await fetch('/api/claim', {
        method: 'POST',
        headers,
        body: JSON.stringify({ address }),
      });
      const data = await res.json().catch(() => null);
      if (!res.ok) throw new Error(data?.msg || 'Request failed');

      if (data?.tx_hash) {
        const fallbackExplorer = faucetInfo.explorer_url
          ? `${faucetInfo.explorer_url.replace(/\/+$/, '')}/tx/${data.tx_hash}`
          : '';
        lastTx = {
          hash: data.tx_hash,
          explorerUrl: data.explorer_url || fallbackExplorer,
        };
      }

      toast({
        message: data?.msg || 'Transaction successful',
        type: 'is-success',
      });
      input = '';
    } catch (error) {
      toast({
        message: error.message || 'An unexpected error occurred.',
        type: 'is-danger',
      });
    } finally {
      if (
        captchaEnabled &&
        executedSinceReset &&
        turnstileLoaded &&
        widgetID !== null &&
        window.turnstile
      ) {
        try {
          window.turnstile.reset(widgetID);
        } catch {
          // Ignore reset errors.
        }
        executedSinceReset = false;
      }
      isLoading = false;
    }
  }

  function formatNetworkName(str) {
    if (!str) return '';
    return str.charAt(0).toUpperCase() + str.slice(1);
  }
</script>

<svelte:head>
  {#if captchaEnabled}
    <script
      src="https://challenges.cloudflare.com/turnstile/v0/api.js?onload={callbackName}&render=explicit"
      async
      defer
    ></script>
  {/if}
</svelte:head>

<main>
  <section class="hero is-fullheight">
    <div class="hero-head">
      <nav class="navbar">
        <div class="container px-5 py-2">
          <div class="navbar-brand">
            <a href="/" class="logo">
              <img src="/logo_dmd_full.svg" alt="DMD Logo" width="174" />
              {#if faucetInfo.testnet}
                <span class="nav-testnet-pill">Testnet</span>
              {/if}
            </a>
          </div>
        </div>
      </nav>
    </div>

    <div class="hero-body">
      <div class="container has-text-centered">
        <div class="column holder">
          {#if faucetInfo.testnet}
            <div class="testnet-banner">
              <span class="testnet-dot"></span>
              <span>Testnet Faucet &middot; {faucetInfo.network}</span>
            </div>
          {/if}

          <h1 class="title">
            Receive {faucetInfo.payout}
            {faucetInfo.symbol} per request
          </h1>
          <h2 class="subtitle">
            Serving from {faucetInfo.account}
          </h2>
          <div class="box">
            <form class="field is-grouped" onsubmit={handleRequest}>
              <p class="control is-expanded">
                <input
                  bind:value={input}
                  class="input is-rounded"
                  type="text"
                  placeholder={inputPlaceholder}
                  autocomplete="off"
                  autocapitalize="off"
                  spellcheck="false"
                />
              </p>
              <p class="control">
                <button
                  type="submit"
                  class="button is-primary is-rounded custom-button"
                  disabled={isLoading || !infoLoaded}
                  class:is-loading={isLoading}
                >
                  Request
                </button>
              </p>
            </form>
          </div>
          <div class="turnstile-container" bind:this={captchaEl}></div>

          {#if lastTx}
            <div class="notification is-light tx-card">
              <button
                type="button"
                class="delete"
                aria-label="Dismiss transaction details"
                onclick={() => (lastTx = null)}
              ></button>
              <p class="tx-label">Transaction submitted</p>
              <p class="tx-hash">{lastTx.hash}</p>
              {#if lastTx.explorerUrl}
                <a
                  class="button is-small is-link is-outlined mt-2 explorer-btn"
                  href={lastTx.explorerUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  View on Block Explorer &nearr;
                </a>
              {/if}
            </div>
          {/if}
        </div>
      </div>
    </div>
  </section>
</main>

<style>
  .holder {
    max-width: 700px;
    margin: 0 auto;
  }
  .logo {
    display: flex;
    align-items: center;
    gap: 12px;
    font-weight: bold;
    color: var(--cobalt);
  }
  .nav-testnet-pill {
    font-size: 0.72rem;
    font-weight: 700;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    padding: 3px 10px;
    border-radius: 999px;
    background-color: rgba(1, 69, 178, 0.12);
    color: var(--cobalt);
    border: 1px solid rgba(1, 69, 178, 0.35);
  }
  .testnet-banner {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 14px;
    padding: 6px 16px;
    border-radius: 999px;
    background-color: rgba(3, 10, 73, 0.08);
    border: 1px solid rgba(1, 69, 178, 0.3);
    color: var(--saphire);
    font-size: 0.85rem;
    font-weight: 700;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }
  .testnet-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background-color: var(--summerSky);
    box-shadow: 0 0 8px var(--summerSky);
  }
  .custom-button {
    background-color: var(--saphire);
    border-radius: 8px;
    font-weight: bold;
  }
  .custom-button:hover {
    background-color: var(--cobalt);
  }
  .input {
    border-radius: 8px;
  }
  .input:focus {
    border-color: var(--saphire);
  }
  .title {
    font-weight: bold;
  }
  .box {
    border-radius: 19px;
  }
  .turnstile-container {
    display: flex;
    justify-content: center;
    margin-top: 12px;
  }
  .turnstile-container:empty {
    margin-top: 0;
  }
  .tx-card {
    margin-top: 16px;
    border-radius: 14px;
    border: 1px solid rgba(1, 69, 178, 0.2);
    background-color: rgba(255, 255, 255, 0.92);
    text-align: left;
  }
  .tx-label {
    font-size: 0.8rem;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--cobalt);
    margin-bottom: 4px;
  }
  .tx-hash {
    font-family: monospace;
    font-size: 0.88rem;
    word-break: break-all;
    color: var(--darkGray);
  }
  .explorer-btn {
    border-color: var(--cobalt);
    color: var(--cobalt);
    font-weight: 600;
  }
  .explorer-btn:hover {
    background-color: var(--cobalt);
    color: var(--white);
  }
</style>
