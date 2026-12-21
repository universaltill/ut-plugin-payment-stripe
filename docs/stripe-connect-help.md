# Connect Stripe from the till

Plugin help topic for Stripe Card Payments 1.13.0 and later (shown in the plugin's docs; core no longer carries a Connect Stripe page). Not switched on yet: the card appears only once Connect Stripe is enabled for the shop.

Connect your shop's Stripe account from the till in about two minutes. You do not copy a key or create any permissions: you sign in to Stripe on your phone and install the Universal Till app there. It costs nothing extra and no money passes through us.

You need your Stripe login. Connecting is on the shop's main till (or a single till). Additional tills, kiosks and the card reader app never show it: they use the main till's connection. Only a manager or admin can connect.

## How to use it

1. Open **Settings, Payments, Card readers**. The **Connect your Stripe account** card is at the top.
2. Tap **Connect Stripe**. The till asks for a manager PIN.
3. The till shows a QR code and, under it, the same link. Scan the code with your phone, or tap **Open the link on this till** to sign in to Stripe in this till's own browser (the full link is also written out under the button). Then sign in to Stripe and allow the Universal Till app. The card says **Connecting Stripe...** while you do. You can use the till for other things meanwhile, and the code stays for 10 minutes. Tap **Cancel** to stop.
4. When Stripe is done, the card shows **Connect this Stripe account?** with the account name, the last four characters of the account number and Test or Live. Check it is your account, then tap **Connect** and enter a manager PIN. Tap **Cancel** if it is not.
5. The card says **Stripe connected**. Add your card reader on the same page.

## What the card tells you

- **Card access is valid and renews by itself.** The till fetches short-lived card access from our cloud and keeps it in memory only, never on disk.
- **Cloud not reachable.** The till keeps working with the card access it already has. When that runs out a card sale is declined ("card connection needs attention") and nothing is charged. Cash is never affected. It never falls back to another key.
- **Needs attention: reconnect Stripe.** Tap **Reconnect Stripe** (manager PIN).
- **Another Stripe account is already connected to this shop.** Nothing was changed. Tap **Disconnect the existing Stripe connection** (manager PIN), then connect again.
- **Connection expired: try again.** The link or the confirmation took longer than 10 to 15 minutes. Start again.
- **Mode does not match.** The shop and the Stripe account are in different modes (test and live). Connect an account of the shop's mode.
- **The cloud cannot be reached.** Connecting needs the internet once. Selling does not.

## Disconnect

Tap **Disconnect Stripe** and enter a manager PIN. This deletes our encrypted copy of the connection and the till stops getting card access. If the cloud is not reachable nothing is changed. You can also remove Universal Till in your Stripe settings.

## If you typed a Stripe key before

The confirm step says the key typed in this plugin's settings will be deleted and replaced. After you tap **Connect** the key is gone and card payments use the connection only. If you disconnect later you have no key until you type one again.

## Use my own key instead

Under **Settings, Plugins** you can type a Stripe key you made yourself in this plugin's settings. It is for shops that cannot use the app.

## What we keep

An encrypted connection in our cloud so your till can get card access. It is deleted when you disconnect or remove the app in Stripe. The plugin keeps only the open connection attempt (its id, and the QR link while it waits) on the till.
